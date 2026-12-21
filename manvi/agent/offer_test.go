package agent

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// TestEveryDispatchPathCarriesTheStepsOffer pins the seam a handler's routing
// hint stands on: whatever path a call takes through the loop — a lone opaque
// call, a scheduled wave of lookups, a slot inside devcouncil_batch — its
// handler sees the offer of the step that made it, in each tool profile.
//
// A handler that names another tool in a refusal asks this offer, so a path
// that dropped it would silently fall back to naming nothing, and a path that
// carried the wrong one would name a tool the model was not given.
func TestEveryDispatchPathCarriesTheStepsOffer(t *testing.T) {
	type seen struct {
		offer   tools.Offer
		present bool
	}
	const (
		opaque   = "probe_opaque"
		lookup   = "probe_lookup"
		extended = "probe_extended"
	)

	profiles := []struct {
		name         string
		coreOnly     bool
		dynamic      bool
		wantExtended bool
		wantActivate bool
	}{
		{name: "core_tools_only", coreOnly: true},
		{name: "dynamic_loading", dynamic: true, wantActivate: true},
		{name: "full_static", wantExtended: true},
	}

	for _, p := range profiles {
		t.Run(p.name, func(t *testing.T) {
			turns := []replay.Turn{
				toolTurn("opaque-1", opaque, `{}`),
				{
					Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "wave-1", Name: lookup, Arguments: json.RawMessage(`{}`)},
						llm.ToolCallBlock{ID: "wave-2", Name: lookup, Arguments: json.RawMessage(`{}`)},
					}},
					StopReason: llm.StopToolUse,
				},
				toolTurn("batch-1", tools.BatchToolName, `{"calls":[{"tool":"`+lookup+`","args":{}}]}`),
				textTurn("done"),
			}
			h := build(t, turns, func(c *Config) { c.CoreToolsOnly = p.coreOnly })

			var mu sync.Mutex
			got := map[llm.CallID]seen{}
			record := func(ctx context.Context, call tools.Call) tools.Result {
				offer, ok := tools.OfferFrom(ctx)
				mu.Lock()
				got[call.ID] = seen{offer: offer, present: ok}
				mu.Unlock()
				return tools.Result{Text: "ok"}
			}
			noop := func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} }
			object := json.RawMessage(`{"type":"object"}`)
			for _, tl := range []tools.Tool{
				{Schema: llm.ToolSchema{Name: opaque, InputSchema: object}, Group: tools.GroupCore, Handler: record},
				{Schema: llm.ToolSchema{Name: lookup, InputSchema: object}, Group: tools.GroupCore, ReadOnly: true, Batchable: true, Handler: record},
				{Schema: llm.ToolSchema{Name: extended, InputSchema: object}, Group: tools.GroupNav, ReadOnly: true, Extended: true, Handler: noop},
				{Schema: llm.ToolSchema{Name: tools.ActivateToolName, InputSchema: object}, Group: tools.GroupCore, ReadOnly: true, DynamicOnly: true, Handler: noop},
				tools.BatchTool(lookup),
			} {
				if err := h.tools.Register(tl); err != nil {
					t.Fatal(err)
				}
			}
			if p.dynamic {
				h.tools.EnableDynamic()
			}

			if _, err := h.loop.Run(t.Context(), userMsg("probe every path")); err != nil {
				t.Fatalf("run: %v", err)
			}

			// The batch slot's ID is derived from the batch call's; find it by
			// elimination rather than by spelling the derivation here.
			var slot llm.CallID
			for id := range got {
				if id != "opaque-1" && id != "wave-1" && id != "wave-2" {
					slot = id
				}
			}
			for _, id := range []llm.CallID{"opaque-1", "wave-1", "wave-2", slot} {
				s, ran := got[id]
				if !ran || id == "" {
					t.Fatalf("call %q did not reach its handler; handlers saw %v", id, got)
				}
				if !s.present {
					t.Fatalf("call %q reached its handler without the step's offer", id)
				}
				if !s.offer.Offers(lookup) {
					t.Errorf("call %q: offer does not carry %s, which the step offered", id, lookup)
				}
				if s.offer.Offers(extended) != p.wantExtended {
					t.Errorf("call %q: offer carries %s = %v, want %v", id, extended, s.offer.Offers(extended), p.wantExtended)
				}
				if s.offer.Offers(tools.ActivateToolName) != p.wantActivate || s.offer.CanActivate(extended) != p.wantActivate {
					t.Errorf("call %q: activation offered = %v, can activate %s = %v, want %v",
						id, s.offer.Offers(tools.ActivateToolName), extended, s.offer.CanActivate(extended), p.wantActivate)
				}
				// Activation is judged per tool, by the rule the loop's own
				// not-offered hint applies: an unregistered name, or one the
				// step already offers, is never "activatable".
				if s.offer.CanActivate("probe_unregistered") || s.offer.CanActivate(lookup) {
					t.Errorf("call %q: offer claims an unregistered or already-offered tool can be activated", id)
				}
			}
		})
	}
}
