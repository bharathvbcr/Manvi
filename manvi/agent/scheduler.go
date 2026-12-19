package agent

import (
	"context"
	"encoding/json/jsontext"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type schedOutcome struct {
	ran    bool
	result tools.Result
}

// schedTask is one admitted leaf tool invocation executed by stepScheduler.
type schedTask struct {
	access    tools.PathAccess
	run       func(ctx context.Context) tools.Result
	deps      []int
	done      chan struct{}
	outcomeCh chan schedOutcome
	started   atomic.Bool
	ran       bool
	abandoned bool
	result    tools.Result
}

// stepScheduler executes admitted tool calls from both Loop.dispatchCalls and
// Loop.runBatch through one bounded worker semaphore (batchConcurrency = 4),
// deterministic read-write path dependency edges, and one cancellation/grace
// mechanism (batchWaitCap, batchCancelGrace).
type stepScheduler struct {
	sem         chan struct{}
	waitCap     time.Duration
	cancelGrace time.Duration
}

func (l *Loop) newStepScheduler() *stepScheduler {
	waitCap := batchWaitCap
	if l.batchWaitCap > 0 {
		waitCap = l.batchWaitCap
	}
	return &stepScheduler{
		sem:         make(chan struct{}, batchConcurrency),
		waitCap:     waitCap,
		cancelGrace: batchCancelGrace,
	}
}

// buildDeps constructs the deterministic dependency DAG for tasks: an earlier
// task j < i becomes a prerequisite of task i whenever their PathAccess
// declarations conflict (read-write, write-read, write-write, or opaque).
func buildDeps(tasks []*schedTask) {
	for i := range tasks {
		tasks[i].done = make(chan struct{})
		tasks[i].outcomeCh = make(chan schedOutcome, 1)
		tasks[i].deps = tasks[i].deps[:0]
		for j := range i {
			if tasks[j].access.ConflictsWith(tasks[i].access) {
				tasks[i].deps = append(tasks[i].deps, j)
			}
		}
	}
}

// execute runs tasks concurrently subject to their dependency DAG, the shared
// batchConcurrency semaphore, and waitCap/cancelGrace bounds. Workers never
// touch Loop state and communicate solely via buffered per-task channels so
// detaching after cancelGrace is race-free.
func (s *stepScheduler) execute(ctx context.Context, tasks []*schedTask) {
	if len(tasks) == 0 {
		return
	}
	buildDeps(tasks)

	runCtx, cancelRun := context.WithTimeoutCause(ctx, s.waitCap, errBatchWaitCap)
	defer cancelRun()

	var wg sync.WaitGroup
	for i, task := range tasks {
		wg.Add(1)
		go func(idx int, t *schedTask) {
			defer wg.Done()
			defer close(t.done)

			// Wait for all conflicting predecessors before acquiring a worker
			// slot so blocked dependents never hold semaphore capacity.
			for _, depIdx := range t.deps {
				select {
				case <-tasks[depIdx].done:
				case <-runCtx.Done():
					t.outcomeCh <- schedOutcome{result: tools.Errorf("not run: %v", batchStopCause(runCtx))}
					return
				}
			}

			select {
			case s.sem <- struct{}{}:
			case <-runCtx.Done():
				t.outcomeCh <- schedOutcome{result: tools.Errorf("not run: %v", batchStopCause(runCtx))}
				return
			}
			defer func() { <-s.sem }()

			if runCtx.Err() != nil {
				t.outcomeCh <- schedOutcome{result: tools.Errorf("not run: %v", batchStopCause(runCtx))}
				return
			}

			t.started.Store(true)
			res := t.run(runCtx)
			if res.CancelledBeforeRun {
				t.outcomeCh <- schedOutcome{result: tools.Errorf("not run: %v", batchStopCause(runCtx))}
				return
			}
			t.outcomeCh <- schedOutcome{ran: true, result: res}
		}(i, task)
	}

	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-runCtx.Done():
		timer := time.NewTimer(s.cancelGrace)
		select {
		case <-waitDone:
			timer.Stop()
		case <-timer.C:
		}
	}

	for _, task := range tasks {
		select {
		case outcome := <-task.outcomeCh:
			task.ran = outcome.ran
			task.result = outcome.result
		default:
			if task.started.Load() {
				task.abandoned = true
			}
			task.result = tools.Errorf("abandoned while running: %v", batchStopCause(runCtx))
		}
	}
}

// isOpaqueCall reports whether call must execute as a full serial barrier.
// devcouncil_batch is not opaque: its inner calls are Batchable lookups that
// share the step scheduler's bounded worker pool with sibling top-level calls.
func (l *Loop) isOpaqueCall(call llm.ToolCallBlock) bool {
	if l.tools == nil {
		return true
	}
	if call.Name == tools.BatchToolName {
		return false
	}
	return l.tools.PathAccess(call.Name, call.Arguments).Opaque
}

type segmentEntry struct {
	call                llm.ToolCallBlock
	refusal             string
	task                *schedTask
	isBatch             bool
	batchShortCircuited bool
	batchPrep           *preparedBatch
	batchSlotTasks      []*schedTask
	batchProceed        chan *preparedBatch
	batchDone           chan tools.Result
	batchResult         tools.Result
}

// dispatchSingleOpaque executes a single opaque barrier call strictly serially.
func (l *Loop) dispatchSingleOpaque(ctx context.Context, out *Outcome, tally *stepTally, call llm.ToolCallBlock) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := l.log.Append(session.ToolCall, session.ToolCallData{
		ID: call.ID, Name: call.Name, Arguments: call.Arguments,
	}); err != nil {
		return err
	}
	result, err := l.runCall(ctx, out, tally, call)
	if err != nil {
		return err
	}
	out.ToolCalls++
	if err := l.recordCall(out, call, result); err != nil {
		return err
	}
	return ctx.Err()
}

// callWouldExceedRepeat reports whether admitting call (or any valid inner call
// of a devcouncil_batch) would exceed RepeatLimit against the current repeat
// ledger, without mutating any Loop state.
func (l *Loop) callWouldExceedRepeat(call llm.ToolCallBlock) bool {
	if l.repeats == nil {
		return false
	}
	if l.repeats.wouldExceed(call.Name, call.Arguments) {
		return true
	}
	if call.Name != tools.BatchToolName {
		return false
	}
	var args struct {
		Calls []jsontext.Value `json:"calls"`
	}
	if err := decodeStrictArgs(call.Arguments, &args); err != nil {
		return false
	}
	var batchPending map[string]int
	if len(args.Calls) > 1 {
		batchPending = make(map[string]int, len(args.Calls))
	}
	for _, rawItem := range args.Calls {
		item, refusal := decodeBatchItem(rawItem)
		if refusal != "" || item.Tool == "" || item.Tool == tools.BatchToolName {
			continue
		}
		if l.tools == nil || !l.tools.Has(item.Tool) || !l.tools.Batchable(item.Tool) || !l.allows(item.Tool) {
			continue
		}
		normalized, normRefusal := l.normalizeAndValidateInnerArgs(item.Tool, item.Args)
		if normRefusal != "" {
			continue
		}
		normBytes := []byte(normalized)
		key := repeatKey(item.Tool, normBytes)
		if l.repeats.count(item.Tool, normBytes)+batchPending[key] >= RepeatLimit {
			return true
		}
		if batchPending != nil {
			batchPending[key]++
		}
	}
	return false
}

// dispatchSegment executes a contiguous run of non-opaque top-level calls (and
// any interleaved devcouncil_batch calls) with:
//  1. Serial admission in original call order on the main goroutine.
//  2. Concurrent DAG execution on one shared 4-worker stepScheduler.
//  3. Serial ToolCall logging, accounting, recordCall, and pendingShown
//     registration in original call order on the main goroutine.
//
// When an admitted call in the current wave is mutating and a later call (or
// inner devcouncil_batch call) would hit RepeatLimit, the segment splits on
// demand before that call so Phase 3 can fold the mutation (resetting repeats
// only if a mutation actually occurred) before admitting the remaining calls in
// a new wave.
func (l *Loop) dispatchSegment(ctx context.Context, out *Outcome, tally *stepTally, calls []llm.ToolCallBlock) error {
	for len(calls) > 0 {
		consumed, err := l.dispatchSegmentWave(ctx, out, tally, calls)
		if err != nil {
			return err
		}
		calls = calls[consumed:]
	}
	return nil
}

func (l *Loop) dispatchSegmentWave(ctx context.Context, out *Outcome, tally *stepTally, calls []llm.ToolCallBlock) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	capBytes := l.toolResultCapBytesFor(ctx)
	entries := make([]segmentEntry, len(calls))
	var tasks []*schedTask

	// Ensure any paused batch RunWith goroutine is always released on exit.
	defer func() {
		for i := range entries {
			if entries[i].batchProceed != nil {
				close(entries[i].batchProceed)
				<-entries[i].batchDone
			}
		}
	}()

	// Phase 1: serial admission in exact original call order.
	hasPriorMutation := false
	consumed := len(calls)
	for i, call := range calls {
		if hasPriorMutation && l.callWouldExceedRepeat(call) {
			entries = entries[:i]
			consumed = i
			break
		}
		entry := &entries[i]
		entry.call = call
		if _, refusal, ok := l.admitCall(out, tally, scopeTopLevel, "", call.Name, call.Arguments); !ok {
			entry.refusal = refusal
			continue
		}

		if call.Name == tools.BatchToolName {
			entry.isBatch = true
			enteredCh := make(chan tools.Call, 1)
			proceedCh := make(chan *preparedBatch, 1)
			doneCh := make(chan tools.Result, 1)
			go func(c llm.ToolCallBlock) {
				res := l.tools.RunWith(ctx, tools.Call{
					ID: c.ID, Name: c.Name, Arguments: c.Arguments,
				}, func(hCtx context.Context, rewritten tools.Call) tools.Result {
					enteredCh <- rewritten
					prep := <-proceedCh
					if prep == nil {
						return tools.Errorf("batch cancelled")
					}
					return assembleBatchResult(hCtx, prep)
				})
				doneCh <- res
			}(call)

			select {
			case rewritten := <-enteredCh:
				prep := l.prepareBatch(ctx, out, tally, rewritten)
				entry.batchPrep = prep
				entry.batchProceed = proceedCh
				entry.batchDone = doneCh
				if prep.badArgs == nil {
					entry.batchSlotTasks = make([]*schedTask, len(prep.slots))
					for sIdx, slot := range prep.slots {
						if slot.refusal != "" {
							continue
						}
						t := l.batchSlotTask(slot)
						entry.batchSlotTasks[sIdx] = t
						tasks = append(tasks, t)
					}
				}
			case res := <-doneCh:
				entry.batchShortCircuited = true
				entry.batchResult = res
			}
			continue
		}

		if l.progress.isMutating(call.Name) {
			hasPriorMutation = true
		}

		callID := call.ID
		toolName := call.Name
		toolArgs := append([]byte(nil), call.Arguments...)
		access := l.tools.PathAccess(toolName, toolArgs)
		t := &schedTask{
			access: access,
			run: func(runCtx context.Context) tools.Result {
				callCtx := tools.WithDeferredShown(tools.WithView(runCtx, tools.View{MaxBytes: capBytes}))
				return l.tools.Run(callCtx, tools.Call{
					ID: callID, Name: toolName, Arguments: toolArgs,
				})
			},
		}
		entry.task = t
		tasks = append(tasks, t)
	}

	// Phase 2: concurrent DAG execution on one shared bounded semaphore.
	if len(tasks) > 0 {
		l.newStepScheduler().execute(ctx, tasks)
	}

	// Hand completed batch slot outcomes to each paused RunWith goroutine so
	// assembleBatchResult, PostExecute, and credential scrubbing finish.
	for i := range entries {
		entry := &entries[i]
		if !entry.isBatch || entry.batchShortCircuited {
			continue
		}
		if entry.batchPrep != nil && entry.batchPrep.badArgs == nil {
			for sIdx, t := range entry.batchSlotTasks {
				if t != nil {
					entry.batchPrep.slots[sIdx].ran = t.ran
					entry.batchPrep.slots[sIdx].result = t.result
				}
			}
		}
		entry.batchProceed <- entry.batchPrep
		close(entry.batchProceed)
		entry.batchProceed = nil
		entry.batchResult = <-entry.batchDone
	}

	// Phase 3: serial fold in exact original call order.
	for i := range entries {
		entry := &entries[i]
		call := entry.call
		if entry.refusal != "" {
			if _, err := l.log.Append(session.ToolCall, session.ToolCallData{
				ID: call.ID, Name: call.Name, Arguments: call.Arguments,
			}); err != nil {
				return consumed, err
			}
			out.ToolCalls++
			if err := l.recordCall(out, call, tools.Result{IsError: true, Text: entry.refusal}); err != nil {
				return consumed, err
			}
			continue
		}

		if entry.isBatch {
			if entry.batchShortCircuited && entry.batchResult.CancelledBeforeRun && ctx.Err() != nil {
				continue
			}
			if _, err := l.log.Append(session.ToolCall, session.ToolCallData{
				ID: call.ID, Name: call.Name, Arguments: call.Arguments,
			}); err != nil {
				return consumed, err
			}
			if !entry.batchShortCircuited {
				ranBefore := tally.ran
				batchProgressed, err := l.foldBatchOutcomes(out, tally, entry.batchPrep)
				if err != nil {
					return consumed, err
				}
				if ctx.Err() == nil {
					if entry.batchResult.IsError {
						l.containerBreaker.observeFailure()
						if tally.ran == ranBefore {
							tally.circling = true
							tally.forceNoProgress = true
						}
					} else if batchProgressed {
						l.containerBreaker.reset()
					}
				}
			}
			out.ToolCalls++
			if err := l.recordCall(out, call, entry.batchResult); err != nil {
				return consumed, err
			}
			continue
		}

		if entry.task.abandoned && l.progress.isMutating(call.Name) {
			out.Mutated = true
			l.unchecked = true
			out.UnenumeratedEffects = true
		}
		if !entry.task.ran && ctx.Err() != nil {
			// Leave unrun calls in openCalls so Loop.Run unwinds them cleanly.
			continue
		}
		if _, err := l.log.Append(session.ToolCall, session.ToolCallData{
			ID: call.ID, Name: call.Name, Arguments: call.Arguments,
		}); err != nil {
			return consumed, err
		}
		if entry.task.ran {
			l.account(out, tally, call.Name, call.Arguments, entry.task.result)
		} else if ctx.Err() == nil {
			tally.forceNoProgress = true
			tally.circling = true
		}
		out.ToolCalls++
		if err := l.recordCall(out, call, entry.task.result); err != nil {
			return consumed, err
		}
	}

	return consumed, ctx.Err()
}
