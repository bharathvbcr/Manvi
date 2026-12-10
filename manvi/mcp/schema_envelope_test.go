package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCallToolParamsSerializesEmptyArgumentsMap(t *testing.T) {
	raw, err := json.Marshal(CallToolParams{
		Name:      "ping",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("marshal CallToolParams: %v", err)
	}
	if !strings.Contains(string(raw), `"arguments":{}`) {
		t.Fatalf("expected explicit empty arguments map in JSON, got %s", raw)
	}
}

func TestCallToolResultDecodes20251125BlocksAndStructuredContent(t *testing.T) {
	wire := `{
		"content": [
			{"type": "text", "text": "summary"},
			{"type": "image", "data": "aGVsbG8=", "mimeType": "image/png"},
			{"type": "resource", "resource": {"uri": "file:///tmp/a.txt", "mimeType": "text/plain", "text": "hello resource"}},
			{"type": "resource_link", "uri": "file:///tmp/b.go", "name": "b.go", "title": "B File", "description": "source", "mimeType": "text/x-go", "size": 42}
		],
		"structuredContent": {"temp": 72, "tags": ["a", "b"]},
		"isError": false
	}`
	var res CallToolResult
	if err := json.Unmarshal([]byte(wire), &res); err != nil {
		t.Fatalf("unmarshal CallToolResult: %v", err)
	}
	if len(res.Content) != 4 {
		t.Fatalf("len(Content) = %d, want 4", len(res.Content))
	}
	if res.Content[2].Type != "resource" || res.Content[2].Resource == nil ||
		res.Content[2].Resource.URI != "file:///tmp/a.txt" || res.Content[2].Resource.Text != "hello resource" {
		t.Fatalf("unexpected resource block: %+v", res.Content[2])
	}
	if res.Content[3].Type != "resource_link" || res.Content[3].URI != "file:///tmp/b.go" ||
		res.Content[3].Name != "b.go" || res.Content[3].Title != "B File" ||
		res.Content[3].Description != "source" || res.Content[3].Size == nil || *res.Content[3].Size != 42 {
		t.Fatalf("unexpected resource_link block: %+v", res.Content[3])
	}
	if string(res.StructuredContent) != `{"temp": 72, "tags": ["a", "b"]}` {
		t.Fatalf("unexpected structuredContent: %s", res.StructuredContent)
	}
}

func TestServerErrorIncludesBoundedHygieneEscapedData(t *testing.T) {
	// Normal -32602 error with structured data.
	se := &serverError{
		server: "demo",
		rpc: &RPCError{
			Code:    CodeInvalidParams,
			Message: "invalid params",
			Data:    json.RawMessage(`{"field":"limit","reason":"must be >= 1"}`),
		},
	}
	got := se.Error()
	if !strings.Contains(got, `"field":"limit"`) || !strings.Contains(got, "-32602") {
		t.Fatalf("expected error.data and code in serverError.Error(), got %q", got)
	}
	var rpcErr *RPCError
	if !errors.As(se, &rpcErr) || rpcErr.Code != CodeInvalidParams {
		t.Fatalf("Unwrap failed: %v", rpcErr)
	}

	// Untrusted control chars, bidi override, and oversized multi-byte UTF-8 data.
	huge := `{"msg":"line1\n\x1b[31m\u202e` + strings.Repeat("🚀", 500) + `"}`
	se2 := &serverError{
		server: "demo",
		rpc: &RPCError{
			Code:    CodeInvalidParams,
			Message: "bad\nmsg\u202e",
			Data:    json.RawMessage(huge),
		},
	}
	got2 := se2.Error()
	if !utf8.ValidString(got2) {
		t.Fatalf("serverError.Error() produced invalid UTF-8")
	}
	if strings.ContainsAny(got2, "\n\r\x1b") || strings.ContainsRune(got2, '\u202e') {
		t.Fatalf("serverError.Error() did not hygiene-escape control/bidi chars: %q", got2)
	}
	if len(got2) > maxRPCErrorMessageBytes+maxRPCErrorDataBytes+256 {
		t.Fatalf("serverError.Error() was not bounded: len=%d", len(got2))
	}

	// Null or empty data does not append a bogus data suffix.
	se3 := &serverError{
		server: "demo",
		rpc: &RPCError{
			Code:    CodeInternalError,
			Message: "boom",
			Data:    json.RawMessage(`null`),
		},
	}
	if strings.Contains(se3.Error(), "data:") {
		t.Fatalf("null data should not append data suffix: %q", se3.Error())
	}
}

const wireInspectStubSource = `package main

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
		var q struct {
			ID     any             ` + "`json:\"id\"`" + `
			Method string          ` + "`json:\"method\"`" + `
			Params json.RawMessage ` + "`json:\"params\"`" + `
		}
		if json.Unmarshal([]byte(line), &q) != nil || q.ID == nil {
			continue
		}
		switch q.Method {
		case "initialize":
			out, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      q.ID,
				"result":  map[string]any{"protocolVersion": "2025-11-25"},
			})
			fmt.Fprintln(os.Stdout, string(out))
		case "tools/call":
			var p struct {
				Name string ` + "`json:\"name\"`" + `
			}
			_ = json.Unmarshal(q.Params, &p)
			if p.Name == "fail_32602" {
				out, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      q.ID,
					"error": map[string]any{
						"code":    -32602,
						"message": "invalid params",
						"data":    map[string]any{"missing": "query", "hint": "bad\nline"},
					},
				})
				fmt.Fprintln(os.Stdout, string(out))
				continue
			}
			out, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      q.ID,
				"result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": string(q.Params)}},
				},
			})
			fmt.Fprintln(os.Stdout, string(out))
		}
	}
}
`

func TestClientCallToolWireEmptyArgsAndRPCErrorData(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(wireInspectStubSource), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "stub")
	if out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("build stub: %v\n%s", err, out)
	}

	c, err := NewClient(ServerConfig{Name: "wire", Command: bin})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Empty map transmits "arguments":{} on the wire.
	res, err := c.CallTool(ctx, "echo_params", map[string]any{})
	if err != nil {
		t.Fatalf("CallTool empty map: %v", err)
	}
	if len(res.Content) != 1 || !strings.Contains(res.Content[0].Text, `"arguments":{}`) {
		t.Fatalf("expected wire params to contain \"arguments\":{}, got %+v", res.Content)
	}

	// Nil map also transmits "arguments":{} (never null).
	resNil, err := c.CallTool(ctx, "echo_params", nil)
	if err != nil {
		t.Fatalf("CallTool nil map: %v", err)
	}
	if len(resNil.Content) != 1 || !strings.Contains(resNil.Content[0].Text, `"arguments":{}`) {
		t.Fatalf("expected wire params for nil map to contain \"arguments\":{}, got %+v", resNil.Content)
	}

	// -32602 error with data surfaces bounded, hygiene-escaped data.
	_, err = c.CallTool(ctx, "fail_32602", map[string]any{})
	if err == nil {
		t.Fatal("expected error from fail_32602")
	}
	if !strings.Contains(err.Error(), `"missing":"query"`) {
		t.Errorf("expected error.data in err.Error(), got %q", err.Error())
	}
	if strings.Contains(err.Error(), "\n") {
		t.Errorf("expected newline in error.data to be hygiene-escaped, got %q", err.Error())
	}
}
