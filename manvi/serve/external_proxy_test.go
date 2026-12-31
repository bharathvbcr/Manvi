package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

type fakeJarvisModule struct{}

func (fakeJarvisModule) Configure(r *Router) error {
	if err := r.Register("jarvis.catalog.list", func(_ context.Context, _ json.RawMessage) (any, *Error) {
		return map[string]any{"entries": []string{"bank.balance"}}, nil
	}); err != nil {
		return err
	}
	if err := r.Register("jarvis.inputs.get", func(_ context.Context, _ json.RawMessage) (any, *Error) {
		return nil, &Error{Code: "E_AGENT_REFUSED", Message: "jarvis.inputs.get is human-only"}
	}); err != nil {
		return err
	}
	// Non-jarvis op that the proxy must NOT expose under namespace "jarvis".
	return r.Register("other.secret.op", func(_ context.Context, _ json.RawMessage) (any, *Error) {
		return map[string]any{"secret": true}, nil
	})
}

func TestExternalModuleProxyTrustAndForwarding(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket peer credentials require unix")
	}
	sockDir := filepath.Join(os.TempDir(), fmt.Sprintf("mext-%d", time.Now().UnixNano()))
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(sockDir) }()
	sockPath := filepath.Join(sockDir, "jarvis.sock")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	remote, err := ListenSocket(ctx, SocketConfig{
		Path:     sockPath,
		Options:  Options{HardRules: true, Modules: []Module{fakeJarvisModule{}}},
		IdleExit: time.Minute,
	})
	if err != nil {
		t.Fatalf("ListenSocket: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- remote.Serve(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	decl := ExternalModuleDecl{
		Name:      "jarvis",
		Namespace: "jarvis",
		Socket:    sockPath,
	}

	// 1. Untrusted declaration must fail closed BEFORE connecting.
	t.Setenv(mcp.TrustListEnv, "")
	t.Setenv(mcp.TrustFileEnv, filepath.Join(t.TempDir(), "empty-trust.json"))
	if _, err := OpenExternalModuleProxy(ctx, t.TempDir(), decl, nil); err == nil {
		t.Fatalf("expected untrusted external module to be refused")
	}

	// 2. Authorize exact SHA-256 fingerprint via MANVI_MCP_TRUST.
	fp := ExternalModuleFingerprint(decl)
	t.Setenv(mcp.TrustListEnv, fp)

	proxy, err := OpenExternalModuleProxy(ctx, t.TempDir(), decl, nil)
	if err != nil {
		t.Fatalf("OpenExternalModuleProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	// Must discover only jarvis.* ops and ignore other.secret.op and built-ins.
	ops := proxy.Operations()
	if len(ops) != 2 || ops[0] != "jarvis.catalog.list" || ops[1] != "jarvis.inputs.get" {
		t.Fatalf("discovered ops = %v, want [jarvis.catalog.list jarvis.inputs.get]", ops)
	}

	// 3. Wire proxy into a Manvi serve.Server and invoke over NDJSON.
	var out bytes.Buffer
	srv := New(&out, Options{HardRules: true, Modules: []Module{proxy}})
	input := strings.Join([]string{
		`{"id":"1","op":"hello","params":{"protocol":1,"host":"test"}}`,
		`{"id":"2","op":"jarvis.catalog.list","params":{}}`,
		`{"id":"3","op":"jarvis.inputs.get","params":{}}`,
		`{"id":"4","op":"other.secret.op","params":{}}`,
	}, "\n") + "\n"

	if err := srv.Serve(ctx, strings.NewReader(input)); err != nil {
		t.Fatalf("srv.Serve: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 response lines, got %d:\n%s", len(lines), out.String())
	}
	byID := map[string]Response{}
	for _, line := range lines {
		var resp Response
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("decode response %q: %v", line, err)
		}
		byID[resp.ID] = resp
	}

	if resp1 := byID["1"]; !resp1.OK || !strings.Contains(string(resp1.Result), "jarvis.catalog.list") {
		t.Fatalf("hello response missing jarvis.catalog.list: %+v", resp1)
	}
	if resp2 := byID["2"]; !resp2.OK || !strings.Contains(string(resp2.Result), "bank.balance") {
		t.Fatalf("jarvis.catalog.list response = %+v", resp2)
	}
	if resp3 := byID["3"]; resp3.OK || resp3.Error == nil || resp3.Error.Code != "E_AGENT_REFUSED" {
		t.Fatalf("jarvis.inputs.get response = %+v, want E_AGENT_REFUSED", resp3)
	}
	if resp4 := byID["4"]; resp4.OK || resp4.Error == nil || resp4.Error.Code != ErrBadRequest {
		t.Fatalf("other.secret.op response = %+v, want E_BAD_REQUEST", resp4)
	}
}

func TestExternalModuleRejectsReservedNamespacesAndCollisions(t *testing.T) {
	for _, reserved := range []string{"policy", "chat", "serve", "hello", "work", "manvi"} {
		err := ValidateExternalModuleDecl(ExternalModuleDecl{
			Name:      "bad",
			Namespace: reserved,
			Socket:    "/tmp/bad.sock",
		})
		if err == nil {
			t.Errorf("ValidateExternalModuleDecl(namespace=%q) = nil, want error", reserved)
		}
	}

	// Collision with an already-registered operation on Router must be rejected.
	r := &Router{handlers: map[string]Handler{
		"jarvis.catalog.list": func(context.Context, json.RawMessage) (any, *Error) { return nil, nil },
	}}
	p := &ExternalModuleProxy{
		decl: ExternalModuleDecl{Name: "jarvis", Namespace: "jarvis"},
		ops:  []string{"jarvis.catalog.list"},
	}
	if err := p.Configure(r); err == nil {
		t.Fatalf("expected Router collision to be rejected")
	}
}
