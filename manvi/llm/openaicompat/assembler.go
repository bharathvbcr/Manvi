package openaicompat

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// callState tracks the lifecycle of one tool-call accumulator in callAssembler.
type callState int

const (
	// callOpening is the initial state while the call's wire id and function
	// name fragments are arriving, before any argument delta has been seen.
	callOpening callState = iota
	// callReceivingArgs begins on the first non-empty argument delta. Once in
	// this state, the function name is complete (if present) and a new
	// non-empty function name opens a distinct call.
	callReceivingArgs
	// callFlushed is entered when the stream ends and any buffered start chunks
	// (such as zero-argument calls) have been emitted.
	callFlushed
)

// callAccumulator holds the in-flight state for a single streamed tool call.
type callAccumulator struct {
	index int
	id    string
	name  string
	args  strings.Builder
	// idFromWire distinguishes an id the server sent from one this package
	// invented. An accumulator is given a synthetic id the moment it is
	// created, so "does it already have an id" cannot answer whether a later
	// fragment's id identifies this call or a different one.
	idFromWire bool
	// started records that the tool-call-start chunk has been emitted, so a
	// call split across many deltas announces itself exactly once.
	started bool
	state   callState
	// block is the chunk block index assigned to this call.
	block int
}

// processNonce is a random per-process token used when minting synthetic tool
// call IDs without a session-scoped CallIDPrefix, preventing cross-process
// collisions even for standalone callers.
var processNonce = initProcessNonce()

// fallbackCallSeq numbers synthetic call IDs minted without a session prefix.
var fallbackCallSeq atomic.Uint64

func initProcessNonce() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("%x", time.Now().UnixNano())
}

// callIDGenerator mints synthetic tool-call IDs when a server omits wire IDs.
//
// When prefix is non-empty (supplied from llm.Request.CallIDPrefix, scoped to
// the active session, turn, and step), IDs are deterministic and traceable
// across process restarts and `manvi run --resume` invocations. When prefix is
// empty (standalone tests or direct adapter calls), it falls back to a
// process-random nonce plus a process-wide atomic sequence so IDs still never
// collide.
type callIDGenerator struct {
	prefix string
	seq    uint64
}

func newCallIDGenerator(prefix string) *callIDGenerator {
	return &callIDGenerator{prefix: strings.TrimSpace(prefix)}
}

func (g *callIDGenerator) next(kind string) string {
	if g != nil && g.prefix != "" {
		g.seq++
		return fmt.Sprintf("call_%s_%s_%d", kind, g.prefix, g.seq)
	}
	return fmt.Sprintf("call_%s_%s_%d", kind, processNonce, fallbackCallSeq.Add(1))
}

// synthesizeCallID mints a process-scoped fallback id for a call the server did
// not identify, when no session-scoped CallIDPrefix is supplied.
func synthesizeCallID(kind string) string {
	return (*callIDGenerator)(nil).next(kind)
}

// callAssembler is the stateful decoder for OpenAI-compatible streamed
// tool_calls deltas.
//
// It isolates each tool call through explicit states (opening -> receiving_args
// -> flushed), accumulates chunked function names without overwriting them,
// buffers argument-before-name deltas until the name arrives, keeps omitted-
// index calls separate from explicit index 0, tracks collided wire IDs so
// callsByID never merges distinct calls, and maintains exact retained-byte
// accounting for the decode limit.
type callAssembler struct {
	// calls are keyed by a slot, which is the wire's index whenever that index
	// is free. It is not always: a server that omits the index makes every call
	// claim slot 0 unless allocated a fresh slot.
	calls map[int]*callAccumulator
	// callsByID resolves a fragment by the id the server gave it, which is the
	// only discriminator left when the index is absent. Once an id has been
	// seen on more than one accumulator, collidedIDs marks it ambiguous so
	// callsByID is never overwritten and never used to merge distinct calls.
	callsByID   map[string]*callAccumulator
	collidedIDs map[string]struct{}
	// openAtIndex is the accumulator a fragment carrying that wire index most
	// recently landed in, so a continuation fragment carrying neither an id nor
	// a name still joins the call it belongs to.
	openAtIndex map[int]*callAccumulator
	// openNoIndex tracks the latest accumulator opened without a wire index,
	// separate from openAtIndex[0], so continuation fragments without index or
	// id append only to the active omitted-index call.
	openNoIndex *callAccumulator
	callOrder   []int

	// argBytes counts tool-call argument bytes accumulated across all calls.
	argBytes int
	// callBytes counts per-call bookkeeping: transport.RetainedAccumulatorBytes
	// per opened accumulator plus the id and name bytes each retains.
	callBytes int

	idGen *callIDGenerator
}

func (a *callAssembler) init() {
	if a.calls == nil {
		a.calls = map[int]*callAccumulator{}
	}
	if a.callsByID == nil {
		a.callsByID = map[string]*callAccumulator{}
	}
	if a.collidedIDs == nil {
		a.collidedIDs = map[string]struct{}{}
	}
	if a.openAtIndex == nil {
		a.openAtIndex = map[int]*callAccumulator{}
	}
}

func (a *callAssembler) setIDGenerator(gen *callIDGenerator) {
	a.idGen = gen
}

// retainedBytes returns the total retained bytes held by all accumulators
// (bookkeeping overhead, ids, names, and argument payloads).
func (a *callAssembler) retainedBytes() int {
	return a.argBytes + a.callBytes
}

func (a *callAssembler) count() int {
	return len(a.calls)
}

func (a *callAssembler) hasCalls() bool {
	return len(a.callOrder) > 0
}

func (a *callAssembler) isCollided(id string) bool {
	if id == "" || a.collidedIDs == nil {
		return false
	}
	_, ok := a.collidedIDs[id]
	return ok
}

// apply folds a slice of tool-call deltas into the assembler's accumulators and
// returns any llm.Chunk events ready to be emitted to the stream consumer.
func (a *callAssembler) apply(deltas []wireToolCall, allocBlock func() int) []llm.Chunk {
	if len(deltas) == 0 {
		return nil
	}
	a.init()
	var chunks []llm.Chunk
	for _, delta := range deltas {
		acc, displaced := a.resolveAccumulator(delta, allocBlock)
		if ch, ok := a.startChunkIfReady(displaced); ok {
			chunks = append(chunks, ch)
		}
		if delta.ID != "" {
			a.callBytes += len(delta.ID) - len(acc.id)
			acc.id = delta.ID
			acc.idFromWire = true
		} else if acc.id == "" {
			acc.id = a.idGen.next("local")
			a.callBytes += len(acc.id)
		}
		if delta.Function.Name != "" && !acc.started {
			switch {
			case delta.Function.Name == acc.name && (delta.ID != "" || delta.Type != "" || delta.Function.Arguments != ""):
				// Repeated header metadata before the call starts: keep acc.name unchanged.
			case acc.name != "" && len(delta.Function.Name) > len(acc.name) && strings.HasPrefix(delta.Function.Name, acc.name):
				// Cumulative prefix update (e.g. "read" -> "read_file").
				a.callBytes += len(delta.Function.Name) - len(acc.name)
				acc.name = delta.Function.Name
			default:
				acc.name += delta.Function.Name
				a.callBytes += len(delta.Function.Name)
			}
		}
		if delta.Function.Arguments != "" {
			if acc.state == callOpening {
				acc.state = callReceivingArgs
			}
			acc.args.WriteString(delta.Function.Arguments)
			a.argBytes += len(delta.Function.Arguments)
		}

		// Defer ChunkToolCallStart until a non-empty argument delta arrives
		// (or stream EOF via flush) so chunked function.name fragments finish
		// assembling even when arguments arrived first.
		switch {
		case !acc.started && acc.name != "" && delta.Function.Arguments != "":
			acc.started = true
			chunks = append(chunks, llm.Chunk{
				Kind:         llm.ChunkToolCallStart,
				BlockIndex:   acc.block,
				ToolCallID:   llm.CallID(acc.id),
				ToolName:     acc.name,
				ArgumentsRaw: acc.args.String(),
			})
		case acc.started && delta.Function.Arguments != "":
			chunks = append(chunks, llm.Chunk{
				Kind:         llm.ChunkToolCallDelta,
				BlockIndex:   acc.block,
				ToolCallID:   llm.CallID(acc.id),
				ToolName:     acc.name,
				ArgumentsRaw: delta.Function.Arguments,
			})
		}
	}
	return chunks
}

// startChunkIfReady emits ChunkToolCallStart once for an unstarted accumulator
// whose function name is non-empty, ensuring a non-empty synthetic ID if none
// arrived on the wire.
func (a *callAssembler) startChunkIfReady(acc *callAccumulator) (llm.Chunk, bool) {
	if acc == nil || acc.started || acc.name == "" {
		return llm.Chunk{}, false
	}
	if acc.id == "" {
		acc.id = a.idGen.next("local")
		a.callBytes += len(acc.id)
	}
	acc.started = true
	return llm.Chunk{
		Kind:         llm.ChunkToolCallStart,
		BlockIndex:   acc.block,
		ToolCallID:   llm.CallID(acc.id),
		ToolName:     acc.name,
		ArgumentsRaw: acc.args.String(),
	}, true
}

// flush transitions all open accumulators to callFlushed and emits
// ChunkToolCallStart for any unstarted call whose function name is non-empty
// (for example, zero-argument calls or chunked-name calls that received no
// argument deltas). It is idempotent.
func (a *callAssembler) flush() []llm.Chunk {
	if len(a.callOrder) == 0 {
		return nil
	}
	sort.Ints(a.callOrder)
	var chunks []llm.Chunk
	for _, slot := range a.callOrder {
		acc := a.calls[slot]
		if acc == nil || acc.state == callFlushed {
			continue
		}
		acc.state = callFlushed
		if ch, ok := a.startChunkIfReady(acc); ok {
			chunks = append(chunks, ch)
		}
	}
	return chunks
}

// ordered returns all accumulated calls in sorted slot order, ensuring every
// non-nil accumulator carries a non-empty ID.
func (a *callAssembler) ordered() []*callAccumulator {
	if len(a.callOrder) == 0 {
		return nil
	}
	sort.Ints(a.callOrder)
	out := make([]*callAccumulator, len(a.callOrder))
	for i, slot := range a.callOrder {
		acc := a.calls[slot]
		if acc != nil && acc.id == "" {
			acc.id = a.idGen.next("local")
			a.callBytes += len(acc.id)
		}
		out[i] = acc
	}
	return out
}

// resolveAccumulator decides which call a tool-call fragment belongs to.
//
// The wire's index is the primary key when present, and omitted-index calls are
// tracked separately from explicit index 0 via openNoIndex. Every call is kept
// isolated in its own accumulator even when a server reuses wire IDs or omits
// index:
//
//   - a fragment with an explicit wire index routes through openAtIndex[*idx]
//     first, never through callsByID ahead of its own index;
//   - a fragment carrying a non-empty function name appends to an accumulator
//     in callOpening (or populates an empty name), and opens a new accumulator
//     whenever the candidate accumulator already has a non-empty name and is in
//     callReceivingArgs;
//   - once a wire id has been claimed by more than one accumulator, callsByID
//     is never overwritten and collidedIDs prevents later fragments from being
//     merged via callsByID; settlement then sees every call and refuses them
//     (llm.RefuseDuplicateIDs).
func (a *callAssembler) resolveAccumulator(delta wireToolCall, allocBlock func() int) (*callAccumulator, *callAccumulator) {
	if delta.Index != nil {
		idx := *delta.Index
		if acc, ok := a.openAtIndex[idx]; ok && a.canContinue(acc, delta, true) {
			a.recordWireID(delta.ID, acc)
			return acc, nil
		}
		if delta.ID != "" && !a.isCollided(delta.ID) {
			if acc, ok := a.callsByID[delta.ID]; ok && a.canContinue(acc, delta, true) && !a.hasExplicitIndex(acc) {
				a.openAtIndex[idx] = acc
				return acc, nil
			}
		}
		return a.openAccumulator(delta, idx, true, allocBlock)
	}

	if a.canContinue(a.openNoIndex, delta, false) {
		a.recordWireID(delta.ID, a.openNoIndex)
		return a.openNoIndex, nil
	}
	if delta.ID != "" && !a.isCollided(delta.ID) {
		if acc, ok := a.callsByID[delta.ID]; ok && a.canContinue(acc, delta, false) {
			a.openNoIndex = acc
			return acc, nil
		}
	}
	return a.openAccumulator(delta, 0, false, allocBlock)
}

func (a *callAssembler) canContinue(acc *callAccumulator, delta wireToolCall, hasIndex bool) bool {
	if acc == nil || acc.state == callFlushed {
		return false
	}
	if delta.ID != "" && acc.idFromWire && acc.id != delta.ID {
		return false
	}
	if !hasIndex {
		if acc.state == callReceivingArgs && (delta.ID != "" || (delta.Function.Name != "" && acc.name != "")) {
			return false
		}
		// Without a wire index, a fragment carrying a non-empty name while the
		// open call already has a name starts a new call whenever it also
		// carries a wire id (including a repeated id on a zero-argument call),
		// arguments, or a call type. Pure name-only continuations without id,
		// type, or arguments still append to the opening call.
		if delta.Function.Name != "" && acc.name != "" && (delta.ID != "" || delta.Function.Arguments != "" || delta.Type != "") {
			return false
		}
		return true
	}
	if delta.Function.Name != "" && acc.name != "" && acc.started && delta.Function.Name != acc.name {
		return false
	}
	return true
}

func (a *callAssembler) recordWireID(id string, acc *callAccumulator) {
	if id == "" {
		return
	}
	if existing, ok := a.callsByID[id]; ok {
		if existing != acc {
			a.collidedIDs[id] = struct{}{}
		}
		return
	}
	a.callsByID[id] = acc
}

func (a *callAssembler) openAccumulator(delta wireToolCall, preferredSlot int, hasIndex bool, allocBlock func() int) (*callAccumulator, *callAccumulator) {
	slot := preferredSlot
	for {
		if _, taken := a.calls[slot]; !taken {
			break
		}
		slot++
	}
	block := 0
	if allocBlock != nil {
		block = allocBlock()
	}
	acc := &callAccumulator{
		index: slot,
		state: callOpening,
		block: block,
	}
	a.callBytes += transport.RetainedAccumulatorBytes
	a.calls[slot] = acc
	a.callOrder = append(a.callOrder, slot)
	var displaced *callAccumulator
	if hasIndex {
		displaced = a.openAtIndex[preferredSlot]
		a.openAtIndex[preferredSlot] = acc
	} else {
		displaced = a.openNoIndex
		a.openNoIndex = acc
	}
	a.recordWireID(delta.ID, acc)
	return acc, displaced
}

// hasExplicitIndex reports whether acc is currently bound to any explicit wire index.
func (a *callAssembler) hasExplicitIndex(acc *callAccumulator) bool {
	for _, open := range a.openAtIndex {
		if open == acc {
			return true
		}
	}
	return false
}
