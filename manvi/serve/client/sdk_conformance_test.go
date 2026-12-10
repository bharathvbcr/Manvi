package client_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/serve/client"
)

type wireFixture struct {
	Name      string          `json:"name"`
	Kind      string          `json:"kind"`
	Request   json.RawMessage `json:"request,omitempty"`
	Response  json.RawMessage `json:"response,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	ExpectOK  *bool           `json:"expect_ok,omitempty"`
	ErrorCode string          `json:"error_code,omitempty"`
}

func TestGoClientSDKWireConformance(t *testing.T) {
	path := filepath.Join("..", "..", "..", "contracts", "serve.conformance.ndjson")
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()

	// Spin up a live serve.Server over io.Pipe to test real round-trips with the generated Go client SDK.
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	srv := serve.New(respW, serve.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(ctx, reqR)
		_ = respW.Close()
	}()
	t.Cleanup(func() {
		_ = reqW.Close()
		cancel()
		<-done
	})

	cli := client.New(reqW, respR)
	hello, err := cli.Hello("jarvis-conformance")
	if err != nil {
		t.Fatalf("client.Hello: %v", err)
	}
	if hello.Protocol != client.ProtocolVersion {
		t.Fatalf("hello.Protocol = %d, want %d", hello.Protocol, client.ProtocolVersion)
	}
	if len(hello.Ops) < 8 {
		t.Fatalf("hello.Ops = %v, want at least 8 always ops", hello.Ops)
	}

	seenErrors := map[string]bool{}
	sc := bufio.NewScanner(f)
	count := 0
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var fx wireFixture
		if err := json.Unmarshal(line, &fx); err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		count++
		switch fx.Kind {
		case "response_decode":
			var resp client.Response
			if err := json.Unmarshal(fx.Response, &resp); err != nil {
				t.Fatalf("%s: unmarshal response: %v", fx.Name, err)
			}
			if !resp.OK {
				t.Fatalf("%s: expected ok=true", fx.Name)
			}
			switch fx.Name {
			case "decode_hello_tristate_absent", "decode_hello_tristate_null":
				var h client.HelloResult
				if err := json.Unmarshal(resp.Result, &h); err != nil {
					t.Fatalf("%s: unmarshal HelloResult: %v", fx.Name, err)
				}
				if h.ManagedProviders != nil {
					t.Fatalf("%s: expected nil ManagedProviders (unknown), got %v", fx.Name, *h.ManagedProviders)
				}
			case "decode_hello_tristate_present_and_unknown_field":
				var h client.HelloResult
				if err := json.Unmarshal(resp.Result, &h); err != nil {
					t.Fatalf("%s: unmarshal HelloResult: %v", fx.Name, err)
				}
				if h.ManagedProviders == nil || len(*h.ManagedProviders) != 2 {
					t.Fatalf("%s: expected 2 ManagedProviders, got %v", fx.Name, h.ManagedProviders)
				}
			case "decode_serve_status":
				var s client.ServeStatusResult
				if err := json.Unmarshal(resp.Result, &s); err != nil {
					t.Fatalf("%s: unmarshal ServeStatusResult: %v", fx.Name, err)
				}
				if len(s.Jobs) != 1 || s.Jobs[0].Phase != client.ServeJobPhaseRunning {
					t.Fatalf("%s: unexpected ServeStatusResult: %+v", fx.Name, s)
				}
			case "decode_policy_decision":
				var d client.RawDecision
				if err := json.Unmarshal(resp.Result, &d); err != nil {
					t.Fatalf("%s: unmarshal RawDecision: %v", fx.Name, err)
				}
				if d.Action != client.PolicyActionAllow {
					t.Fatalf("%s: action = %q, want allow", fx.Name, d.Action)
				}
			}
		case "error_code":
			var resp client.Response
			if err := json.Unmarshal(fx.Response, &resp); err != nil {
				t.Fatalf("%s: unmarshal error response: %v", fx.Name, err)
			}
			if resp.OK || resp.Error == nil || resp.Error.Code != fx.ErrorCode {
				t.Fatalf("%s: got %+v, want error %q", fx.Name, resp, fx.ErrorCode)
			}
			seenErrors[resp.Error.Code] = true
		case "version_caps":
			var caps client.VersionCapabilities
			if err := json.Unmarshal(fx.Payload, &caps); err != nil {
				t.Fatalf("%s: unmarshal VersionCapabilities: %v", fx.Name, err)
			}
			if fx.Name == "version_caps_socket_supported" && !caps.SupportsSocketServe() {
				t.Fatalf("%s: expected SupportsSocketServe() == true", fx.Name)
			}
			if fx.Name == "version_caps_socket_absent" && caps.SupportsSocketServe() {
				t.Fatalf("%s: expected SupportsSocketServe() == false", fx.Name)
			}
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if count == 0 {
		t.Fatal("no fixtures loaded")
	}
	if len(seenErrors) != 21 {
		t.Fatalf("tested %d error codes, want 21", len(seenErrors))
	}
}
