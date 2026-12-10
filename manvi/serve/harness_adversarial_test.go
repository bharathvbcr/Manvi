package serve

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// harness.resolve inline specs: the 4 KiB bound the managed-plane doc cites
// and the unknown-field and size behaviour of the op.
func TestAdversarialResolveInlineSizeAndStrictness(t *testing.T) {
	h := newTestResolver(t)
	ctx := context.Background()
	call := func(params string) *Error {
		_, e := h.resolve(ctx, json.RawMessage(params))
		return e
	}
	if e := call(`{"session_id":"s","provider":"claude","spec":{"kind":"named","name":"registered"},"tier":"x"}`); e == nil {
		t.Error("unknown top-level param accepted")
	}
	if e := call(`{"session_id":"s","provider":"claude","spec":{"kind":"named","name":"registered","posture":"x"}}`); e == nil {
		t.Error("unknown spec param accepted")
	}
	if e := call(`{"session_id":"s","provider":"claude","spec":{"kind":"named","name":"../x"}}`); e == nil {
		t.Error("traversal name accepted")
	}
	big := strings.Repeat("a", 200*1024)
	inline := `{"session_id":"s","provider":"claude","spec":{"kind":"inline","inline":{"name":"big","sections":[{"name":"house-rules","order":70,"text":"` + big + `"}]}}}`
	if e := call(inline); e == nil {
		t.Error("a 200 KiB inline spec was accepted; the documented request bound is 4 KiB")
	}
	// Root: confinement. A root anywhere on disk is read for repo specs.
	outside := scanRepo(t, map[string]string{".devcouncil/harness/secretspec.json": `{"name":"secretspec","sections":[{"name":"house-rules","order":70,"text":"outside"}]}`})
	if _, e := h.resolve(ctx, json.RawMessage(`{"session_id":"s","provider":"claude","root":"`+outside+`","spec":{"kind":"repo","name":"secretspec"}}`)); e == nil {
		t.Log("root is not confined to any workspace (same as scan roots; no workspace notion in serve)")
	}
}
