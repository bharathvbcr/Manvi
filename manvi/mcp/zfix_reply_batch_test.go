package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMalformedRepliesRejectedAcrossClientMethods(t *testing.T) {
	cases := []struct {
		name     string
		rawReply func(id any) string
	}{
		{
			name: "missing_result_and_error",
			rawReply: func(id any) string {
				return fmt.Sprintf(`{"jsonrpc":"2.0","id":%v}`, id)
			},
		},
		{
			name: "null_result",
			rawReply: func(id any) string {
				return fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":null}`, id)
			},
		},
		{
			name: "null_error",
			rawReply: func(id any) string {
				return fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"error":null}`, id)
			},
		},
		{
			name: "both_result_and_error",
			rawReply: func(id any) string {
				return fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":{"content":[]},"error":{"code":-32603,"message":"boom"}}`, id)
			},
		},
		{
			name: "null_result_and_error",
			rawReply: func(id any) string {
				return fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":null,"error":{"code":-32603,"message":"boom"}}`, id)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runMethod := func(t *testing.T, targetMethod string, invoke func(ctx context.Context, c *Client) error) {
				t.Helper()
				c := newPipeClient(t, "malformed-"+tc.name, func(line []byte, send func(any)) {
					var req map[string]any
					if json.Unmarshal(line, &req) != nil || req["id"] == nil {
						return
					}
					switch req["method"] {
					case "initialize":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      req["id"],
							"result":  map[string]any{"protocolVersion": ProtocolVersionLatest},
						})
					case targetMethod:
						send(json.RawMessage(tc.rawReply(req["id"])))
					}
				})

				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()

				err := invoke(ctx, c)
				if err == nil {
					t.Fatalf("%s with %s: got nil error, want protocol error", targetMethod, tc.name)
				}
				if errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("%s with %s timed out instead of failing promptly: %v", targetMethod, tc.name, err)
				}
			}

			t.Run("CallTool", func(t *testing.T) {
				runMethod(t, "tools/call", func(ctx context.Context, c *Client) error {
					_, err := c.CallTool(ctx, "broken", map[string]any{})
					return err
				})
			})
			t.Run("ListTools", func(t *testing.T) {
				runMethod(t, "tools/list", func(ctx context.Context, c *Client) error {
					_, err := c.ListTools(ctx)
					return err
				})
			})
			t.Run("ListResources", func(t *testing.T) {
				runMethod(t, "resources/list", func(ctx context.Context, c *Client) error {
					_, err := c.ListResources(ctx)
					return err
				})
			})
		})
	}
}

func TestValidEmptyToolAndListResultsStillSucceed(t *testing.T) {
	c := newPipeClient(t, "empty-ok", func(line []byte, send func(any)) {
		var req map[string]any
		if json.Unmarshal(line, &req) != nil || req["id"] == nil {
			return
		}
		switch req["method"] {
		case "initialize":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"result":  map[string]any{"protocolVersion": ProtocolVersionLatest},
			})
		case "tools/call":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"result":  map[string]any{"content": []any{}},
			})
		case "tools/list":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"result":  map[string]any{"tools": []any{}},
			})
		case "resources/list":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"result":  map[string]any{},
			})
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	res, err := c.CallTool(ctx, "noop", map[string]any{})
	if err != nil {
		t.Fatalf("CallTool valid empty content failed: %v", err)
	}
	if res == nil || res.IsError || len(res.Content) != 0 {
		t.Fatalf("unexpected empty CallTool result: %+v", res)
	}
	tools, err := c.ListTools(ctx)
	if err != nil || len(tools) != 0 {
		t.Fatalf("ListTools valid empty failed: tools=%v err=%v", tools, err)
	}
	resources, err := c.ListResources(ctx)
	if err != nil || len(resources) != 0 {
		t.Fatalf("ListResources valid empty failed: resources=%v err=%v", resources, err)
	}
}

func TestBatch20250326SingleAndMultiItemRepliesResolvePromptly(t *testing.T) {
	var (
		mu          sync.Mutex
		pendingReqs []map[string]any
		pingReply   map[string]any
		pingDone    = make(chan struct{}, 1)
	)

	c := newPipeClient(t, "batch-2025-03-26", func(line []byte, send func(any)) {
		var msg map[string]any
		if json.Unmarshal(line, &msg) != nil {
			return
		}
		if _, hasMethod := msg["method"]; !hasMethod {
			// Client reply to server-initiated ping.
			if msg["id"] == "srv-ping-1" {
				mu.Lock()
				pingReply = msg
				mu.Unlock()
				select {
				case pingDone <- struct{}{}:
				default:
				}
			}
			return
		}
		id := msg["id"]
		if id == nil {
			return
		}
		switch msg["method"] {
		case "initialize":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"protocolVersion": ProtocolVersion20250326},
			})
		case "tools/list":
			// Single-item batch reply.
			send([]any{
				map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"result": map[string]any{
						"tools": []any{
							map[string]any{"name": "alpha", "inputSchema": map[string]any{"type": "object"}},
						},
					},
				},
			})
		case "tools/call":
			// Collect two concurrent calls and reply in a single multi-item batch
			// that also includes a server notification and a server-initiated ping.
			mu.Lock()
			pendingReqs = append(pendingReqs, msg)
			if len(pendingReqs) == 2 {
				r1, r2 := pendingReqs[0], pendingReqs[1]
				pendingReqs = nil
				mu.Unlock()
				p1, _ := r1["params"].(map[string]any)
				p2, _ := r2["params"].(map[string]any)
				send([]any{
					map[string]any{
						"jsonrpc": "2.0",
						"method":  "notifications/tools/list_changed",
					},
					map[string]any{
						"jsonrpc": "2.0",
						"id":      r2["id"],
						"result":  map[string]any{"content": []any{map[string]any{"type": "text", "text": "out:" + p2["name"].(string)}}},
					},
					map[string]any{
						"jsonrpc": "2.0",
						"id":      "srv-ping-1",
						"method":  "ping",
					},
					map[string]any{
						"jsonrpc": "2.0",
						"id":      r1["id"],
						"result":  map[string]any{"content": []any{map[string]any{"type": "text", "text": "out:" + p1["name"].(string)}}},
					},
				})
				return
			}
			mu.Unlock()
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Single-item batch reply via ListTools.
	listed, err := c.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools single-item batch failed: %v", err)
	}
	if len(listed) != 1 || listed[0].Name != "alpha" {
		t.Fatalf("unexpected ListTools result: %+v", listed)
	}
	if _, ok := c.CachedTool("alpha"); !ok {
		t.Fatal("expected alpha to be cached after ListTools")
	}

	// Two concurrent CallTool requests answered in one multi-item batch.
	var (
		wg         sync.WaitGroup
		resA, resB *CallToolResult
		errA, errB error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		resA, errA = c.CallTool(ctx, "tool_a", map[string]any{})
	}()
	go func() {
		defer wg.Done()
		resB, errB = c.CallTool(ctx, "tool_b", map[string]any{})
	}()
	wg.Wait()

	if errA != nil || errB != nil {
		t.Fatalf("concurrent batch CallTool failed: errA=%v errB=%v", errA, errB)
	}
	if len(resA.Content) != 1 || resA.Content[0].Text != "out:tool_a" {
		t.Fatalf("tool_a got wrong result: %+v", resA)
	}
	if len(resB.Content) != 1 || resB.Content[0].Text != "out:tool_b" {
		t.Fatalf("tool_b got wrong result: %+v", resB)
	}

	// Notification inside the batch cleared the tool cache.
	if _, ok := c.CachedTool("alpha"); ok {
		t.Fatal("expected notifications/tools/list_changed inside batch to clear tool cache")
	}

	// Server ping inside the batch was answered.
	select {
	case <-pingDone:
		mu.Lock()
		got := pingReply
		mu.Unlock()
		if got["error"] != nil {
			t.Fatalf("expected empty result for ping, got %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client reply to server ping in batch")
	}
}

func TestBatchOutside20250326FailsPendingImmediately(t *testing.T) {
	for _, version := range []string{ProtocolVersionLatest, "2025-06-18", ProtocolVersionLegacy} {
		t.Run(version, func(t *testing.T) {
			c := newPipeClient(t, "non-batch-"+version, func(line []byte, send func(any)) {
				var req map[string]any
				if json.Unmarshal(line, &req) != nil || req["id"] == nil {
					return
				}
				switch req["method"] {
				case "initialize":
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      req["id"],
						"result":  map[string]any{"protocolVersion": version},
					})
				case "tools/call":
					send([]any{
						map[string]any{
							"jsonrpc": "2.0",
							"id":      req["id"],
							"result":  map[string]any{"content": []any{map[string]any{"type": "text", "text": "unexpected"}}},
						},
					})
				}
			})

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			_, err := c.CallTool(ctx, "echo", map[string]any{})
			if err == nil {
				t.Fatalf("expected protocol error for batch array under %s", version)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("CallTool hung until timeout under %s: %v", version, err)
			}
			if !strings.Contains(err.Error(), "batch") {
				t.Fatalf("expected error to mention batch violation, got: %v", err)
			}
		})
	}
}

func TestInvalidBatchElementsFailAllPendingImmediately(t *testing.T) {
	badBatches := []struct {
		name  string
		frame string
	}{
		{"non_object_element", `[{"jsonrpc":"2.0","id":1,"result":{"content":[]}}, 42]`},
		{"missing_result_and_error", `[{"jsonrpc":"2.0","id":1,"result":{"content":[]}}, {"jsonrpc":"2.0","id":2}]`},
		{"unmatchable_id", `[{"jsonrpc":"2.0","id":1,"result":{"content":[]}}, {"jsonrpc":"2.0","id":"bad","result":{}}]`},
		{"non_rpc_object_mixed_with_rpc", `[{"jsonrpc":"2.0","id":1,"result":{"content":[]}}, {"level":"info","msg":"hi"}]`},
		{"truncated_rpc_batch", `[{"jsonrpc":"2.0","id":1,"result":`},
	}

	for _, tc := range badBatches {
		t.Run(tc.name, func(t *testing.T) {
			in := &recordingStdin{}
			c := &Client{
				cfg:        ServerConfig{Name: "bad-batch"},
				stdin:      in,
				initResult: &InitializeResult{ProtocolVersion: ProtocolVersion20250326},
				pending: map[int64]chan *Response{
					1: make(chan *Response, 1),
					2: make(chan *Response, 1),
				},
			}
			ch1, ch2 := c.pending[1], c.pending[2]

			c.dispatch([]byte(tc.frame))

			if len(c.pending) != 0 {
				t.Fatalf("expected all pending calls to be failed, %d left", len(c.pending))
			}
			for id, ch := range map[int64]chan *Response{1: ch1, 2: ch2} {
				if len(ch) != 1 {
					t.Fatalf("pending call %d was not failed", id)
				}
				resp := <-ch
				if !resp.synthetic || resp.Error == nil {
					t.Fatalf("pending call %d got non-synthetic or non-error reply: %+v", id, resp)
				}
			}
		})
	}
}

func TestNonRPCBracketChatterIgnoredWithoutFailingCalls(t *testing.T) {
	chatterLines := []string{
		`[INFO] server booting`,
		`[2026-12-13] ready`,
		`[1, 2, 3]`,
		`[]`,
		`[{"level":"info","msg":"structured log"}]`,
		`[1, {"level":"debug"}]`,
	}

	for _, version := range []string{ProtocolVersionLatest, ProtocolVersion20250326} {
		t.Run(version, func(t *testing.T) {
			c := newPipeClient(t, "chatty-"+version, func(line []byte, send func(any)) {
				var req map[string]any
				if json.Unmarshal(line, &req) != nil || req["id"] == nil {
					return
				}
				switch req["method"] {
				case "initialize":
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      req["id"],
						"result":  map[string]any{"protocolVersion": version},
					})
				case "tools/call":
					for _, noise := range chatterLines {
						send(json.RawMessage(noise))
					}
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      req["id"],
						"result":  map[string]any{"content": []any{map[string]any{"type": "text", "text": "real-output"}}},
					})
				}
			})

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			res, err := c.CallTool(ctx, "echo", map[string]any{})
			if err != nil {
				t.Fatalf("CallTool failed despite only non-RPC '[' chatter: %v", err)
			}
			if len(res.Content) != 1 || res.Content[0].Text != "real-output" {
				t.Fatalf("unexpected result: %+v", res)
			}
		})
	}
}
