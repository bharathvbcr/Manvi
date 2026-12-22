package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// Opus 5.6 and Sonnet 5.6 answer a thinking block whose prefix changed with a
// 400 on every account (platform.claude.com, preserved-thinking/prefix-checks).
// These tests build the later requests and compare their prefix with the one
// each block was produced under, on both models.

var enforcedModels = []string{"claude-opus-5-6", "claude-sonnet-5-6"}

const boundElsewhere = `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` +
	"`signature` in `thinking`" + ` block. The block is bound to a different conversation. Remove the block."}}`

// searching is a Config tune that serves model with hosted web search at uses
// (zero is off).
func (c *convo) searching(model string, uses int, chatOnly bool) func(*Config, *bus.Bus) {
	return func(cfg *Config, _ *bus.Bus) {
		a := anthropic.New(c.url, adaptertest.Secret("sk-FIXTURE-not-a-real-key"))
		if err := a.SetWebSearch(uses); err != nil {
			c.t.Fatal(err)
		}
		cfg.Provider, cfg.Model, cfg.ChatOnly = a, model, chatOnly
	}
}

func hasHostedSearch(req wireRequest) bool {
	return strings.Contains(string(req.Tools), "web_search_20250305")
}

// A chat-only turn forbids tool calls. The hosted search tool and its system
// note must stay where they were: leaving them out changes tools and system
// under every block already in the conversation.
func TestHostedSearchKeepsThePrefixAcrossAChatOnlyTurn(t *testing.T) {
	for _, model := range enforcedModels {
		t.Run(model, func(t *testing.T) {
			c := newConvo(t, []string{
				thinkingToolStep(0), thinkingAnswer("sig-a"),
				thinkingAnswer("sig-b"),
				thinkingToolStep(4), thinkingAnswer("sig-c"),
			}, nil)
			advRegister(t, c.reg, "echo")
			for i, chatOnly := range []bool{false, true, false} {
				if err := c.turn("p", fmt.Sprintf("turn %d", i), c.searching(model, 3, chatOnly)); err != nil {
					t.Fatal(err)
				}
			}
			reqs := c.requests()
			if len(reqs) != 5 {
				t.Fatalf("requests = %d, want 5", len(reqs))
			}
			assertFrameStable(t, reqs)
			if n := assertPrefixesPreserved(t, reqs); n < 5 {
				t.Fatalf("only %d replays were checked", n)
			}
			if !hasHostedSearch(reqs[2]) {
				t.Error("the chat-only request dropped the hosted search tool")
			}
			for i, b := range c.advBodies() {
				if none := strings.Contains(string(b.ToolChoice), `"none"`); none != (i == 2) {
					t.Errorf("request %d tool_choice = %s", i, b.ToolChoice)
				}
			}
			if n := len(signedBlocks(t, reqs[4])); n != 4 {
				t.Errorf("the last request replays %d signed blocks, want all 4", n)
			}
		})
	}
}

// Turning search off, on again, or changing its bound between turns has to take
// effect, and it changes tools. The blocks from before it must go.
func TestHostedSearchChangeBetweenTurnsStripsEarlierReasoning(t *testing.T) {
	for _, model := range enforcedModels {
		for _, wrapped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/metered=%v", model, wrapped), func(t *testing.T) {
				c := newConvo(t, []string{
					thinkingToolStep(0), thinkingAnswer("sig-a"),
					thinkingToolStep(2), thinkingAnswer("sig-b"),
					thinkingToolStep(4), thinkingAnswer("sig-c"),
					thinkingToolStep(6), thinkingAnswer("sig-d"),
					thinkingToolStep(8), thinkingAnswer("sig-e"),
				}, nil)
				advRegister(t, c.reg, "echo")
				for i, uses := range []int{3, 0, 3, 5, 5} {
					tune := c.searching(model, uses, false)
					if err := c.turn("p", fmt.Sprintf("turn %d", i), func(cfg *Config, b *bus.Bus) {
						tune(cfg, b)
						if wrapped {
							cfg.Provider = forwarding{&budget.Provider{Inner: cfg.Provider}, cfg.Provider}
						}
					}); err != nil {
						t.Fatal(err)
					}
				}
				reqs := c.requests()
				if n := assertPrefixesPreserved(t, reqs); n < 3 {
					t.Fatalf("only %d replays were checked", n)
				}
				// The first request after each change replays nothing from before it.
				for _, i := range []int{2, 4, 6} {
					if n := len(signedBlocks(t, reqs[i])); n != 0 {
						t.Errorf("request %d replays %d blocks produced under another tool set", i, n)
					}
				}
				for i, want := range []bool{true, true, false, false, true, true, true, true, true, true} {
					if got := hasHostedSearch(reqs[i]); got != want {
						t.Errorf("request %d carries hosted search = %v, want %v", i, got, want)
					}
				}
				// Nothing changed before the last turn, so it costs no reasoning.
				if n := len(signedBlocks(t, reqs[8])); n != 2 {
					t.Errorf("the unchanged turn replays %d signed blocks, want the 2 of the turn before it", n)
				}
			})
		}
	}
}

// Every wrapper a provider can sit behind has to pass the answer on: one that
// does not makes a search change look like no change.
func TestProviderWrappersForwardTheHostedFrame(t *testing.T) {
	a := anthropic.New("", nil)
	if err := a.SetWebSearch(3); err != nil {
		t.Fatal(err)
	}
	req := llm.Request{Model: "claude-opus-5-6", Tools: []llm.ToolSchema{{Name: "echo"}}}
	want := llm.HostedFrameOf(a, req)
	if want == "" {
		t.Fatal("the adapter reports nothing for a request that carries hosted search")
	}
	for name, p := range map[string]llm.Provider{
		"budget": &budget.Provider{Inner: a}, "redact": &redact.Provider{Inner: a}, "replay": replay.NewRecord(a),
	} {
		if got := llm.HostedFrameOf(p, req); got != want {
			t.Errorf("%s: HostedFrame = %q, want %q", name, got, want)
		}
	}
	req.Tools = nil
	if got := llm.HostedFrameOf(a, req); got != "" {
		t.Errorf("a request without tools reports %q", got)
	}
}

// forwarding answers HostedFrame through the metering wrapper and sends the
// request straight to the adapter, so the test needs no ledger.
type forwarding struct {
	*budget.Provider
	send llm.Provider
}

func (f forwarding) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return f.send.Stream(ctx, req)
}

// A turn that died between a tool result and its answer leaves the log mid tool
// round. A tool-set growth waits for the next boundary; a search change cannot,
// because this turn's requests already carry it.
func TestHostedSearchChangeAfterAnInterruptedToolRound(t *testing.T) {
	c := newConvo(t, nil, nil)
	advServe(t, c, []string{thinkingToolStep(0), thinkingToolStep(2), thinkingAnswer("sig-b"), thinkingAnswer("sig-c")}, map[int]int{1: 403})
	advRegister(t, c.reg, "echo")
	if err := c.turn("p", "one", c.searching("claude-opus-5-6", 3, false)); err == nil {
		t.Fatal("the refused request did not fail the turn")
	}
	for _, p := range []string{"two", "three"} {
		if err := c.turn("p", p, c.searching("claude-opus-5-6", 0, false)); err != nil {
			t.Fatal(err)
		}
	}
	reqs := c.requests()
	if n := assertPrefixesPreserved(t, reqs); n < 1 {
		t.Fatal("no replay was checked")
	}
	if n := len(signedBlocks(t, reqs[2])); n != 0 {
		t.Errorf("the first request without search replays %d blocks signed with it", n)
	}
}

// A search turn that pauses before its result is answered by the next response,
// which opens with that result. Both stay as they were sent: dropping either
// changes what the second response's thinking was produced behind.
func TestPausedSearchIsReplayedAsItWasSent(t *testing.T) {
	const use = `event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"q\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

`
	const result = `event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[]}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

`
	for _, model := range enforcedModels {
		t.Run(model, func(t *testing.T) {
			c := newConvo(t, []string{
				wireStart + wireThinkingBlock(0, "look it up", "sig-p") + use + wireFinish("pause_turn"),
				wireStart + result + wireThinkingBlock(1, "found", "sig-q") + wireTextBlock(2, "done") + wireFinish("end_turn"),
				thinkingAnswer("sig-r"),
			}, nil)
			advRegister(t, c.reg, "echo")
			for _, p := range []string{"one", "two"} {
				if err := c.turn("p", p, c.searching(model, 3, false)); err != nil {
					t.Fatal(err)
				}
			}
			reqs := c.requests()
			if len(reqs) != 3 {
				t.Fatalf("requests = %d, want 3", len(reqs))
			}
			advAppendOnly(t, reqs)
			last := string(c.raw[2])
			if !strings.Contains(last, `"server_tool_use"`) || !strings.Contains(last, `"web_search_tool_result"`) {
				t.Errorf("the later request lost the search exchange: %s", last)
			}
			if n := len(signedBlocks(t, reqs[2])); n != 2 {
				t.Errorf("the later request replays %d signed blocks, want 2", n)
			}
		})
	}
}

// rejecting serves script, but answers a request that replays any signature in
// bad with the documented 400.
func rejecting(t *testing.T, c *convo, script []string, bad ...string) {
	t.Helper()
	served := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		c.mu.Lock()
		defer c.mu.Unlock()
		c.raw = append(c.raw, body)
		for _, sig := range bad {
			if strings.Contains(string(body), `"signature":"`+sig+`"`) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, boundElsewhere)
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, script[min(served, len(script)-1)])
		served++
	}))
	t.Cleanup(srv.Close)
	c.url = srv.URL
}

// A conversation whose blocks the API refuses would fail the same way on every
// later turn. The refusal is recorded as a boundary, the request is sent once
// more without the earlier reasoning, and what is produced afterwards is kept.
func TestRejectedThinkingIsStrippedOnceAndTheConversationCarriesOn(t *testing.T) {
	for _, model := range enforcedModels {
		t.Run(model, func(t *testing.T) {
			c := newConvo(t, nil, nil)
			rejecting(t, c, []string{
				thinkingToolStep(0), thinkingAnswer("sig-a"),
				thinkingToolStep(2), thinkingAnswer("sig-b"),
				thinkingAnswer("sig-c"),
			}, "sig-a")
			advRegister(t, c.reg, "echo")
			// The changed prompt puts a notice on the refused request, which the
			// second attempt must carry in the same place.
			for i, system := range []string{"p", "p2", "p2"} {
				if err := c.turn(system, fmt.Sprintf("turn %d", i), c.searching(model, 0, false)); err != nil {
					t.Fatalf("turn %d: %v", i, err)
				}
			}
			reqs := c.requests()
			if len(reqs) != 6 {
				t.Fatalf("requests = %d, want 6 (one refused, one retry)", len(reqs))
			}
			if n := len(signedBlocks(t, reqs[3])); n != 0 {
				t.Errorf("the retry still replays %d signed blocks", n)
			}
			for i, req := range reqs {
				if p := advPlacementProblems(t, req); len(p) != 0 {
					t.Errorf("request %d: %v", i, p)
				}
			}
			if n := assertPrefixesPreserved(t, reqs[3:]); n < 1 {
				t.Fatal("no replay after the retry was checked")
			}
			if n := len(signedBlocks(t, reqs[5])); n != 2 {
				t.Errorf("the next turn replays %d signed blocks, want the 2 produced after the refusal", n)
			}
			frames := advFrames(t, c.log)
			if last := frames[len(frames)-1]; last.Why != session.WhyThinkingRejected {
				t.Errorf("the refusal is not in the log: %+v", last)
			}
		})
	}
}

// Mid tool round the refused request ends in tool results. The retry strips the
// open turn's reasoning too, and the conversation still carries on.
func TestRejectedThinkingMidToolRoundRecovers(t *testing.T) {
	c := newConvo(t, nil, nil)
	rejecting(t, c, []string{thinkingToolStep(0), thinkingToolStep(2), thinkingAnswer("sig-a"), thinkingAnswer("sig-b")}, "sig-0")
	advRegister(t, c.reg, "echo")
	for _, p := range []string{"one", "two"} {
		if err := c.turn("p", p, c.searching("claude-opus-5-6", 0, false)); err != nil {
			t.Fatal(err)
		}
	}
	reqs := c.requests()
	if n := assertPrefixesPreserved(t, reqs[2:]); n < 1 {
		t.Fatal("no replay after the retry was checked")
	}
	if n := len(signedBlocks(t, reqs[len(reqs)-1])); n != 2 {
		t.Errorf("the last request replays %d signed blocks, want sig-2 and sig-a", n)
	}
}

// The same 400 with no signed block to remove is not retried.
func TestRejectedThinkingWithNothingToStripFails(t *testing.T) {
	c := newConvo(t, nil, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		c.mu.Lock()
		c.raw = append(c.raw, body)
		c.mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, boundElsewhere)
	}))
	t.Cleanup(srv.Close)
	c.url = srv.URL
	advRegister(t, c.reg, "echo")
	if err := c.turn("p", "one", c.searching("claude-opus-5-6", 0, false)); err == nil {
		t.Fatal("the refusal was hidden")
	}
	if n := len(c.requests()); n != 1 {
		t.Errorf("%d requests were sent, want 1", n)
	}
}

// The frame is read back from a log that may be scrubbed. A scrubber that
// rewrites the recorded value must not make every turn look like a change.
func TestScrubbedHostedFrameIsNotAChangeEveryTurn(t *testing.T) {
	log := session.NewLog()
	log.SetScrubber(func(s string) string { return strings.ReplaceAll(s, "web_search_20250305:3:", "[redacted]") })
	c := newConvo(t, twoTurnScript(), log)
	advRegister(t, c.reg, "echo")
	for _, p := range []string{"one", "two", "three"} {
		if err := c.turn("p", p, c.searching("claude-opus-5-6", 3, false)); err != nil {
			t.Fatal(err)
		}
	}
	if frames := advFrames(t, c.log); len(frames) != 1 || !strings.HasPrefix(frames[0].Hosted, "[redacted]") {
		t.Fatalf("frames = %+v, want the opening one alone, scrubbed", frames)
	}
	reqs := c.requests()
	if n := len(signedBlocks(t, reqs[len(reqs)-1])); n != 5 {
		t.Errorf("the last request replays %d signed blocks, want all 5", n)
	}
}
