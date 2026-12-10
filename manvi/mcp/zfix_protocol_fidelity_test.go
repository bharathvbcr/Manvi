package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// newPipeClient creates an in-memory Client connected to a test server callback
// via io.Pipe so protocol wire frames can be inspected directly without spawning
// a subprocess.
func newPipeClient(t *testing.T, name string, serve func(reqLine []byte, send func(any))) *Client {
	t.Helper()
	clientStdinR, clientStdinW := io.Pipe()
	serverStdoutR, serverStdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()
	_ = stderrW.Close()

	c := &Client{
		cfg:        ServerConfig{Name: name},
		stdin:      clientStdinW,
		stdout:     serverStdoutR,
		stderr:     stderrR,
		pending:    make(map[int64]chan *Response),
		doneCh:     make(chan struct{}),
		stderrDone: make(chan struct{}),
	}
	go c.readLoop()
	go c.stderrLoop()

	var writeMu sync.Mutex
	send := func(frame any) {
		raw, err := json.Marshal(frame)
		if err != nil {
			return
		}
		writeMu.Lock()
		_, _ = serverStdoutW.Write(append(raw, '\n'))
		writeMu.Unlock()
	}

	go func() {
		defer serverStdoutW.Close()
		reader := bufio.NewReader(clientStdinR)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				serve(line, send)
			}
			if err != nil {
				return
			}
		}
	}()

	t.Cleanup(func() {
		_ = c.Close()
		_ = clientStdinR.Close()
		_ = serverStdoutW.Close()
	})
	return c
}

func TestCallToolSerializesEmptyArgumentsObjectOnTheWire(t *testing.T) {
	var (
		mu       sync.Mutex
		captured string
	)
	c := newPipeClient(t, "strict", func(line []byte, send func(any)) {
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
			mu.Lock()
			captured = string(line)
			mu.Unlock()
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"result":  map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}},
			})
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := c.CallTool(ctx, "ping_tool", map[string]any{})
	if err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "ok" {
		t.Fatalf("unexpected result: %+v", res)
	}

	mu.Lock()
	wire := captured
	mu.Unlock()
	if !strings.Contains(wire, `"arguments":{}`) {
		t.Fatalf("wire payload omitted empty arguments map: %s", wire)
	}

	// Also verify nil map normalizes to "arguments":{}.
	if _, err := c.CallTool(ctx, "ping_tool", nil); err != nil {
		t.Fatalf("CallTool(nil) failed: %v", err)
	}
	mu.Lock()
	wire = captured
	mu.Unlock()
	if !strings.Contains(wire, `"arguments":{}`) {
		t.Fatalf("wire payload for nil arguments did not serialize empty object: %s", wire)
	}
}

func TestServerErrorIncludesBoundedEscapedRPCErrorData(t *testing.T) {
	longDetail := strings.Repeat("x", unroutablePreview+100)
	c := newPipeClient(t, "validator", func(line []byte, send func(any)) {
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
			params, _ := req["params"].(map[string]any)
			name, _ := params["name"].(string)
			switch name {
			case "bad_params":
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      req["id"],
					"error": map[string]any{
						"code":    CodeInvalidParams,
						"message": "Invalid params",
						"data": map[string]any{
							"field":  "limit",
							"reason": "must be integer\n\x1b[31mred\x1b[0m",
						},
					},
				})
			case "huge_data":
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      req["id"],
					"error": map[string]any{
						"code":    CodeInvalidParams,
						"message": "Invalid params",
						"data":    map[string]any{"detail": longDetail},
					},
				})
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := c.CallTool(ctx, "bad_params", map[string]any{})
	if err == nil {
		t.Fatal("expected error from -32602 response")
	}
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != CodeInvalidParams {
		t.Fatalf("expected unwrapped *RPCError -32602, got %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "limit") || !strings.Contains(msg, "must be integer") {
		t.Errorf("error string omitted RPCError.Data details: %s", msg)
	}
	if strings.Contains(msg, "\n") || strings.Contains(msg, "\x1b") {
		t.Errorf("error string left raw control characters unescaped: %q", msg)
	}

	_, err = c.CallTool(ctx, "huge_data", map[string]any{})
	if err == nil {
		t.Fatal("expected error from huge_data")
	}
	if len(err.Error()) > unroutablePreview+200 {
		t.Errorf("error string was not bounded: len=%d (%s)", len(err.Error()), err.Error())
	}
	if !strings.Contains(err.Error(), "…") {
		t.Errorf("bounded error string missing truncation ellipsis: %s", err.Error())
	}
}

func TestClientCachesToolsAndClearsOnListChanged(t *testing.T) {
	var sendNotif func(any)
	var sendMu sync.Mutex

	c := newPipeClient(t, "cache-srv", func(line []byte, send func(any)) {
		sendMu.Lock()
		sendNotif = send
		sendMu.Unlock()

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
		case "tools/list":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"result": map[string]any{
					"tools": []any{
						map[string]any{
							"name":        "search",
							"description": "search docs",
							"inputSchema": map[string]any{
								"type":       "object",
								"required":   []string{"query"},
								"properties": map[string]any{"query": map[string]any{"type": "string"}},
							},
						},
					},
				},
			})
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, ok := c.CachedTool("search"); ok {
		t.Fatal("cache should be empty before ListTools")
	}

	if _, err := c.ListTools(ctx); err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	tool, ok := c.CachedTool("search")
	if !ok || tool.Name != "search" || len(tool.InputSchema) == 0 {
		t.Fatalf("expected cached tool with InputSchema, got ok=%v tool=%+v", ok, tool)
	}

	// Send notifications/tools/list_changed and wait for cache invalidation.
	sendMu.Lock()
	sn := sendNotif
	sendMu.Unlock()
	sn(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/tools/list_changed",
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := c.CachedTool("search"); !ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("tool cache was not cleared after notifications/tools/list_changed")
}

func TestManagerCachedToolClearsOnReconnect(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	bin := filepath.Join(dir, exeName("reconn"))
	const script = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)

func main() {
	r := bufio.NewReader(os.Stdin)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		var q map[string]any
		if json.Unmarshal([]byte(line), &q) != nil || q["id"] == nil {
			continue
		}
		var res map[string]any
		switch q["method"] {
		case "initialize":
			res = map[string]any{"protocolVersion": "2025-11-25"}
		case "tools/list":
			res = map[string]any{"tools": []any{map[string]any{
				"name":        "echo",
				"inputSchema": map[string]any{"type": "object", "required": []string{"msg"}},
			}}}
		case "tools/call":
			// Exit after replying so Manager must reconnect on next Client().
			out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": q["id"], "result": map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "bye"}},
			}})
			fmt.Fprintln(os.Stdout, string(out))
			return
		}
		out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": q["id"], "result": res})
		fmt.Fprintln(os.Stdout, string(out))
	}
}
`
	if err := os.WriteFile(src, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("building reconnect stub: %v\n%s", err, out)
	}

	mgr := NewManager(dir)
	t.Cleanup(mgr.CloseAll)
	if err := mgr.RegisterServer(ServerConfig{Name: "reconn", Command: bin}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client1, err := mgr.Client(ctx, "reconn")
	if err != nil {
		t.Fatalf("Client failed: %v", err)
	}
	if _, err := client1.ListTools(ctx); err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	if _, ok := mgr.CachedTool("reconn", "echo"); !ok {
		t.Fatal("expected CachedTool hit after ListTools")
	}

	// Trigger exit on server, wait for client1 to die, then reconnect.
	if _, err := client1.CallTool(ctx, "echo", map[string]any{"msg": "hi"}); err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}
	select {
	case <-client1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("client1 did not observe server exit")
	}

	if _, ok := mgr.CachedTool("reconn", "echo"); ok {
		t.Fatal("CachedTool should not return stale entry from dead client")
	}
	client2, err := mgr.Client(ctx, "reconn")
	if err != nil {
		t.Fatalf("reconnect Client failed: %v", err)
	}
	if client2 == client1 {
		t.Fatal("expected fresh Client on reconnect")
	}
	if _, ok := mgr.CachedTool("reconn", "echo"); ok {
		t.Fatal("CachedTool should be empty on fresh reconnected client before ListTools")
	}
}

func TestCallToolResultDecodesMCP20251125Payloads(t *testing.T) {
	raw := `{
		"content": [
			{"type": "text", "text": "summary"},
			{"type": "resource", "resource": {"uri": "file:///a.txt", "mimeType": "text/plain", "text": "body"}},
			{"type": "resource_link", "uri": "file:///b.go", "name": "b.go", "title": "B", "description": "source", "mimeType": "text/x-go", "size": 42}
		],
		"structuredContent": {"count": 3, "items": ["a", "b"]},
		"isError": false
	}`
	var res CallToolResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("unmarshaling CallToolResult: %v", err)
	}
	if len(res.Content) != 3 {
		t.Fatalf("expected 3 content blocks, got %d", len(res.Content))
	}
	if res.Content[1].Resource == nil || res.Content[1].Resource.URI != "file:///a.txt" || res.Content[1].Resource.Text != "body" {
		t.Errorf("embedded resource not decoded: %+v", res.Content[1])
	}
	link := res.Content[2]
	if link.Type != "resource_link" || link.URI != "file:///b.go" || link.Name != "b.go" || link.Title != "B" ||
		link.Description != "source" || link.MIMEType != "text/x-go" || link.Size == nil || *link.Size != 42 {
		t.Errorf("resource_link not decoded: %+v", link)
	}
	if !strings.Contains(string(res.StructuredContent), `"count": 3`) {
		t.Errorf("structuredContent not decoded: %s", string(res.StructuredContent))
	}
}

func TestValidateToolArguments(t *testing.T) {
	schema := json.RawMessage(`{
		"type": "object",
		"required": ["name", "count"],
		"additionalProperties": false,
		"properties": {
			"name": {"type": "string"},
			"count": {"type": "integer"},
			"ratio": {"type": "number"},
			"active": {"type": "boolean"},
			"tags": {"type": "array"},
			"meta": {"type": "object"},
			"nullable": {"type": ["string", "null"]}
		}
	}`)

	// Valid payload.
	if err := ValidateToolArguments(schema, map[string]any{
		"name":     "alpha",
		"count":    float64(3),
		"ratio":    1.5,
		"active":   true,
		"tags":     []any{"a"},
		"meta":     map[string]any{"k": "v"},
		"nullable": nil,
	}); err != nil {
		t.Fatalf("valid arguments rejected: %v", err)
	}

	cases := []struct {
		name    string
		schema  json.RawMessage
		args    map[string]any
		wantErr string
	}{
		{
			name:    "missing required",
			schema:  schema,
			args:    map[string]any{"name": "alpha"},
			wantErr: `missing required argument "count"`,
		},
		{
			name:    "wrong string type",
			schema:  schema,
			args:    map[string]any{"name": 123, "count": 1},
			wantErr: `argument "name": expected string`,
		},
		{
			name:    "float for integer",
			schema:  schema,
			args:    map[string]any{"name": "a", "count": 1.5},
			wantErr: `argument "count": expected integer`,
		},
		{
			name:    "string for number",
			schema:  schema,
			args:    map[string]any{"name": "a", "count": 1, "ratio": "1.5"},
			wantErr: `argument "ratio": expected number`,
		},
		{
			name:    "additionalProperties false",
			schema:  schema,
			args:    map[string]any{"name": "a", "count": 1, "extra": true},
			wantErr: `unexpected argument "extra"`,
		},
		{
			name:    "non-object top-level schema",
			schema:  json.RawMessage(`{"type":"string"}`),
			args:    map[string]any{},
			wantErr: `schema expects top-level type string`,
		},
		{
			name:    "boolean false schema",
			schema:  json.RawMessage(`false`),
			args:    map[string]any{},
			wantErr: `does not accept any arguments`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateToolArguments(tc.schema, tc.args)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}

	// Unsupported Draft 2020-12 keywords (e.g., $ref, oneOf, pattern) are not rejected locally.
	draft2020 := json.RawMessage(`{"type":"object","properties":{"x":{"oneOf":[{"type":"string"},{"type":"integer"}],"pattern":"^[a-z]+$"}}}`)
	if err := ValidateToolArguments(draft2020, map[string]any{"x": "ANY"}); err != nil {
		t.Errorf("Draft 2020-12 keywords should be left to server, got error: %v", err)
	}
}
