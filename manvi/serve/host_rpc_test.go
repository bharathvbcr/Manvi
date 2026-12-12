package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"
)

func TestHostRPCBidirectionalRoundTrip(t *testing.T) {
	hostToSrvR, hostToSrvW := io.Pipe()
	srvToHostR, srvToHostW := io.Pipe()

	hostRPC := NewHostRPC(false)
	srv := New(srvToHostW, Options{
		Posture: PostureHost,
		HostRPC: hostRPC,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(ctx, hostToSrvR)
	}()

	// Host reader loop: handles both normal responses and reverse budget.* requests.
	hostResponses := make(chan Response, 4)
	go func() {
		sc := bufio.NewScanner(srvToHostR)
		for sc.Scan() {
			line := sc.Bytes()
			var frame struct {
				ID     string          `json:"id"`
				Op     string          `json:"op"`
				Params json.RawMessage `json:"params"`
				OK     *bool           `json:"ok"`
				Result json.RawMessage `json:"result"`
				Error  *Error          `json:"error"`
			}
			if err := json.Unmarshal(line, &frame); err != nil {
				continue
			}
			if frame.Op == "budget.reserve" {
				reply, _ := json.Marshal(Response{
					ID:     frame.ID,
					OK:     true,
					Result: json.RawMessage(`{"attempt_id":99,"reserved_nano_usd":12345}`),
				})
				_, _ = hostToSrvW.Write(append(reply, '\n'))
				continue
			}
			if frame.OK != nil {
				hostResponses <- Response{ID: frame.ID, OK: *frame.OK, Result: frame.Result, Error: frame.Error}
			}
		}
	}()

	// Send hello with budget_authority: true.
	helloLine, _ := json.Marshal(Request{
		ID:     "1",
		Op:     OpHello,
		Params: json.RawMessage(`{"protocol":2,"host":"gitpulse","budget_authority":true}`),
	})
	if _, err := hostToSrvW.Write(append(helloLine, '\n')); err != nil {
		t.Fatal(err)
	}
	var resp Response
	select {
	case resp = <-hostResponses:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for hello response")
	}
	if !resp.OK {
		t.Fatalf("hello failed: %+v", resp.Error)
	}
	var hr HelloResult
	if err := json.Unmarshal(resp.Result, &hr); err != nil {
		t.Fatal(err)
	}
	if !hr.BudgetRPC || !hostRPC.BudgetAuthorityEnabled() {
		t.Fatalf("BudgetRPC=%v enabled=%v, want both true", hr.BudgetRPC, hostRPC.BudgetAuthorityEnabled())
	}

	// Now issue a reverse RPC from harness -> host.
	var res struct {
		AttemptID       uint64 `json:"attempt_id"`
		ReservedNanoUSD int64  `json:"reserved_nano_usd"`
	}
	callCtx, callCancel := context.WithTimeout(ctx, 2*time.Second)
	defer callCancel()
	if err := hostRPC.Call(callCtx, "budget.reserve", map[string]any{"provider": "xai", "model": "grok-4.6"}, &res); err != nil {
		t.Fatalf("hostRPC.Call failed: %v", err)
	}
	if res.AttemptID != 99 || res.ReservedNanoUSD != 12345 {
		t.Fatalf("res = %+v, want attempt_id=99 reserved=12345", res)
	}

	// Close host pipe; subsequent reverse calls must fail closed.
	_ = hostToSrvW.Close()
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after EOF")
	}
	if err := hostRPC.Call(context.Background(), "budget.reserve", nil, nil); !errors.Is(err, ErrHostUnavailable) {
		t.Fatalf("Call after disconnect = %v, want ErrHostUnavailable", err)
	}
}
