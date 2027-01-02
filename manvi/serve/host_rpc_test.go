package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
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
		Params: json.RawMessage(`{"protocol":1,"host":"gitpulse","budget_authority":true}`),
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

type mockHostController struct {
	w         io.WriteCloser
	responses chan Response
	mu        sync.Mutex
	seenOps   []string
	seenKinds []string
}

func startMockHostController(t *testing.T, r io.Reader, w io.WriteCloser, attemptID uint64) *mockHostController {
	t.Helper()
	hc := &mockHostController{
		w:         w,
		responses: make(chan Response, 8),
	}
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			var frame struct {
				ID     string          `json:"id"`
				Op     string          `json:"op"`
				Params json.RawMessage `json:"params"`
				OK     *bool           `json:"ok"`
				Result json.RawMessage `json:"result"`
				Error  *Error          `json:"error"`
			}
			if err := json.Unmarshal(sc.Bytes(), &frame); err != nil {
				continue
			}
			if frame.Op != "" {
				hc.mu.Lock()
				hc.seenOps = append(hc.seenOps, frame.Op)
				hc.mu.Unlock()
				switch frame.Op {
				case budget.OpBudgetReserve:
					resRaw, _ := json.Marshal(budget.HostReserveResult{
						AttemptID:       attemptID,
						ReservedNanoUSD: 54321,
					})
					reply, _ := json.Marshal(Response{ID: frame.ID, OK: true, Result: resRaw})
					_, _ = w.Write(append(reply, '\n'))
				case OpHostBudgetAuthorizeCredit:
					var p BudgetAuthorizeCreditParams
					_ = json.Unmarshal(frame.Params, &p)
					hc.mu.Lock()
					hc.seenKinds = append(hc.seenKinds, p.Kind)
					hc.mu.Unlock()
					resRaw, _ := json.Marshal(BudgetAuthorizeCreditResult{
						Allowed:                  true,
						AuthorizedUSDCeilingNano: 5_000_000_000,
						ReasonCode:               "ok",
					})
					reply, _ := json.Marshal(Response{ID: frame.ID, OK: true, Result: resRaw})
					_, _ = w.Write(append(reply, '\n'))
				}
				continue
			}
			if frame.OK != nil {
				hc.responses <- Response{ID: frame.ID, OK: *frame.OK, Result: frame.Result, Error: frame.Error}
			}
		}
	}()
	return hc
}

func (hc *mockHostController) send(t *testing.T, req Request) Response {
	t.Helper()
	line, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hc.w.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-hc.responses:
		return resp
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for response to %s (%s)", req.Op, req.ID)
		return Response{}
	}
}

func (hc *mockHostController) recordedKinds() []string {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	out := make([]string, len(hc.seenKinds))
	copy(out, hc.seenKinds)
	return out
}

func TestHostRPCMultiAttachReconnect(t *testing.T) {
	hostRPC := NewHostRPC(false)
	srv := New(io.Discard, Options{
		Posture: PostureHost,
		HostRPC: hostRPC,
	})

	attachController := func(attemptID uint64, helloParams string) (*mockHostController, chan error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan error, 1)
		go func() {
			done <- srv.Attach(context.Background(), inR, outW)
			_ = outW.Close()
		}()
		hc := startMockHostController(t, outR, inW, attemptID)
		resp := hc.send(t, Request{
			ID:     "hello",
			Op:     OpHello,
			Params: json.RawMessage(helloParams),
		})
		if !resp.OK {
			t.Fatalf("hello failed: %+v", resp.Error)
		}
		return hc, done
	}

	// Controller A attaches, negotiates budget_authority, completes reverse RPC, disconnects.
	hcA, doneA := attachController(101, `{"protocol":1,"host":"gitpulse-a","budget_authority":true}`)
	if !hostRPC.BudgetAuthorityEnabled() {
		t.Fatal("expected BudgetAuthorityEnabled() == true after controller A hello")
	}
	var resA budget.HostReserveResult
	callCtxA, cancelA := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelA()
	if err := hostRPC.Call(callCtxA, budget.OpBudgetReserve, budget.HostReserveParams{Provider: "xai", Model: "grok-4"}, &resA); err != nil {
		t.Fatalf("controller A reverse RPC failed: %v", err)
	}
	if resA.AttemptID != 101 {
		t.Fatalf("controller A attempt_id = %d, want 101", resA.AttemptID)
	}
	_ = hcA.w.Close()
	select {
	case err := <-doneA:
		if err != nil {
			t.Fatalf("controller A Attach returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("controller A Attach did not exit after EOF")
	}
	if err := hostRPC.Call(context.Background(), budget.OpBudgetReserve, nil, nil); !errors.Is(err, ErrHostUnavailable) {
		t.Fatalf("Call after controller A disconnect = %v, want ErrHostUnavailable", err)
	}
	// Detached, the authority controller A negotiated stays in force so spend
	// fails closed (ErrHostUnavailable above) instead of running unbrokered.
	if !hostRPC.BudgetAuthorityEnabled() {
		t.Fatal("expected BudgetAuthorityEnabled() == true while detached after controller A")
	}

	// Controller B attaches to the same Server and completes a reverse RPC without ErrHostUnavailable.
	hcB, doneB := attachController(202, `{"protocol":1,"host":"gitpulse-b","budget_authority":true}`)
	if !hostRPC.BudgetAuthorityEnabled() {
		t.Fatal("expected BudgetAuthorityEnabled() == true after controller B hello")
	}
	var resB budget.HostReserveResult
	callCtxB, cancelB := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelB()
	if err := hostRPC.Call(callCtxB, budget.OpBudgetReserve, budget.HostReserveParams{Provider: "xai", Model: "grok-4"}, &resB); err != nil {
		t.Fatalf("controller B reverse RPC failed: %v", err)
	}
	if resB.AttemptID != 202 {
		t.Fatalf("controller B attempt_id = %d, want 202", resB.AttemptID)
	}
	_ = hcB.w.Close()
	select {
	case err := <-doneB:
		if err != nil {
			t.Fatalf("controller B Attach returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("controller B Attach did not exit after EOF")
	}
}

func TestHostRPCSocketTakeover(t *testing.T) {
	dir := socketTestDir(t)
	sockPath := filepath.Join(dir, "manvi.sock")
	hostRPC := NewHostRPC(false)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ss, err := ListenSocket(ctx, SocketConfig{
		Path:     sockPath,
		IdleExit: 5 * time.Second,
		Options: Options{
			Posture: PostureHost,
			HostRPC: hostRPC,
		},
	})
	if err != nil {
		t.Fatalf("ListenSocket: %v", err)
	}
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- ss.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-serveErr:
		case <-time.After(3 * time.Second):
		}
	})

	// Controller A connects, enables budget_authority, and serves a reverse RPC.
	connA, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("dial A: %v", err)
	}
	t.Cleanup(func() { _ = connA.Close() })
	hcA := startMockHostController(t, connA, connA, 301)
	if resp := hcA.send(t, Request{
		ID:     "hello-a",
		Op:     OpHello,
		Params: json.RawMessage(`{"protocol":1,"host":"gitpulse-a","budget_authority":true}`),
	}); !resp.OK {
		t.Fatalf("hello A failed: %+v", resp.Error)
	}
	var resA budget.HostReserveResult
	callCtxA, cancelA := context.WithTimeout(ctx, 2*time.Second)
	defer cancelA()
	if err := hostRPC.Call(callCtxA, budget.OpBudgetReserve, budget.HostReserveParams{Provider: "xai", Model: "grok-4"}, &resA); err != nil {
		t.Fatalf("reverse RPC on controller A failed: %v", err)
	}
	if resA.AttemptID != 301 {
		t.Fatalf("controller A attempt_id = %d, want 301", resA.AttemptID)
	}

	// Controller B connects and takes over the socket server.
	connB, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("dial B: %v", err)
	}
	t.Cleanup(func() { _ = connB.Close() })
	hcB := startMockHostController(t, connB, connB, 302)
	takeResp := hcB.send(t, Request{
		ID:     "takeover-b",
		Op:     OpServeTakeover,
		Params: json.RawMessage(`{}`),
	})
	if !takeResp.OK {
		t.Fatalf("serve.takeover failed: %+v", takeResp.Error)
	}
	var tr ServeTakeoverResult
	if err := json.Unmarshal(takeResp.Result, &tr); err != nil {
		t.Fatalf("decode ServeTakeoverResult: %v", err)
	}
	if !tr.TookOver {
		t.Fatalf("ServeTakeoverResult = %+v, want took_over=true", tr)
	}
	if resp := hcB.send(t, Request{
		ID:     "hello-b",
		Op:     OpHello,
		Params: json.RawMessage(`{"protocol":1,"host":"gitpulse-b","budget_authority":true}`),
	}); !resp.OK {
		t.Fatalf("hello B failed: %+v", resp.Error)
	}
	var resB budget.HostReserveResult
	callCtxB, cancelB := context.WithTimeout(ctx, 2*time.Second)
	defer cancelB()
	if err := hostRPC.Call(callCtxB, budget.OpBudgetReserve, budget.HostReserveParams{Provider: "xai", Model: "grok-4"}, &resB); err != nil {
		t.Fatalf("reverse RPC on controller B after takeover failed: %v", err)
	}
	if resB.AttemptID != 302 {
		t.Fatalf("controller B attempt_id = %d, want 302", resB.AttemptID)
	}
}

func TestHostRPCBudgetAuthorityResetOnUnbindAndHello(t *testing.T) {
	t.Run("initialEnabled false: hello-negotiated authority is sticky for the process", func(t *testing.T) {
		hostRPC := NewHostRPC(false)
		hostCreditAuth := NewHostRelayCreditAuthorizer(hostRPC, 300*time.Millisecond)
		creditAuthProvider := func() RelayCreditAuthorizer {
			if hostRPC.BudgetAuthorityEnabled() {
				return hostCreditAuth
			}
			return nil
		}
		srv := New(io.Discard, Options{Posture: PostureHost, HostRPC: hostRPC})

		// attachSilent attaches a controller that answers hello but never
		// serves a budget.* reverse RPC.
		attachSilent := func() (*mockHostController, io.WriteCloser, chan error) {
			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			done := make(chan error, 1)
			go func() {
				done <- srv.Attach(context.Background(), inR, outW)
				_ = outW.Close()
			}()
			hc := &mockHostController{w: inW, responses: make(chan Response, 8)}
			go func() {
				sc := bufio.NewScanner(outR)
				for sc.Scan() {
					var frame struct {
						ID     string          `json:"id"`
						Op     string          `json:"op"`
						OK     *bool           `json:"ok"`
						Result json.RawMessage `json:"result"`
						Error  *Error          `json:"error"`
					}
					if err := json.Unmarshal(sc.Bytes(), &frame); err != nil || frame.Op != "" || frame.OK == nil {
						continue
					}
					hc.responses <- Response{ID: frame.ID, OK: *frame.OK, Result: frame.Result, Error: frame.Error}
				}
			}()
			return hc, inW, done
		}
		detach := func(inW io.WriteCloser, done chan error) {
			_ = inW.Close()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Attach returned error: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Attach did not exit after EOF")
			}
		}
		hello := func(hc *mockHostController, id, params string) map[string]json.RawMessage {
			resp := hc.send(t, Request{ID: id, Op: OpHello, Params: json.RawMessage(params)})
			if !resp.OK {
				t.Fatalf("hello %s failed: %+v", id, resp.Error)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(resp.Result, &fields); err != nil {
				t.Fatalf("decode hello %s result: %v", id, err)
			}
			return fields
		}
		wantEnforced := func(id string, fields map[string]json.RawMessage) {
			if got := string(fields["budget_authority_enforced"]); got != "true" {
				t.Fatalf("hello %s result budget_authority_enforced = %q, want true", id, got)
			}
		}

		// Controller A negotiates budget authority, then detaches.
		hcA, inA, doneA := attachSilent()
		resA := hello(hcA, "a", `{"protocol":1,"host":"a","budget_authority":true}`)
		if !hostRPC.BudgetAuthorityEnabled() {
			t.Fatal("expected controller A to enable budget authority")
		}
		detach(inA, doneA)
		if !hostRPC.BudgetAuthorityEnabled() {
			t.Fatal("expected BudgetAuthorityEnabled() == true while detached after controller A")
		}

		// Controller B omits the field, then sends true, then false: none of
		// them lowers the authority this process has already negotiated.
		hcB, inB, doneB := attachSilent()
		for i, params := range []string{
			`{"protocol":1,"host":"b"}`,
			`{"protocol":1,"host":"b","budget_authority":true}`,
			`{"protocol":1,"host":"b","budget_authority":false}`,
		} {
			id := "b" + string(rune('0'+i))
			res := hello(hcB, id, params)
			if !hostRPC.BudgetAuthorityEnabled() {
				t.Fatalf("hello %s (%s) lowered budget authority; it is sticky for the process", id, params)
			}
			wantEnforced(id, res)
		}
		wantEnforced("a", resA)

		// B is attached but does not serve budget.authorize_credit: spend is
		// still routed to the host broker and refused, never run unbrokered.
		auth := creditAuthProvider()
		if auth == nil {
			t.Fatal("credit authorizer resolved to nil under a non-budget controller; spend would run unbrokered")
		}
		if _, err := auth.AuthorizeSpend(context.Background(), RelayCreditAuthRequest{RootTaskID: "t", Kind: "spawn", RequestID: "r", EstimatedCostNano: 1}); err == nil {
			t.Fatal("AuthorizeSpend succeeded although the attached controller never answered budget.authorize_credit")
		}
		detach(inB, doneB)
	})

	t.Run("initialEnabled true remains startup floor across reconnects", func(t *testing.T) {
		hostRPC := NewHostRPC(true)
		srv := New(io.Discard, Options{Posture: PostureHost, HostRPC: hostRPC})
		if !hostRPC.BudgetAuthorityEnabled() {
			t.Fatal("expected initialEnabled=true to be active immediately")
		}

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan error, 1)
		go func() {
			done <- srv.Attach(context.Background(), inR, outW)
			_ = outW.Close()
		}()
		hc := startMockHostController(t, outR, inW, 1)
		resp := hc.send(t, Request{
			ID:     "h1",
			Op:     OpHello,
			Params: json.RawMessage(`{"protocol":1,"host":"cli","budget_authority":false}`),
		})
		if !resp.OK {
			t.Fatalf("hello failed: %+v", resp.Error)
		}
		if !hostRPC.BudgetAuthorityEnabled() {
			t.Fatal("initialEnabled=true must remain the floor even when hello sends budget_authority:false")
		}
		_ = inW.Close()
		<-done
		if !hostRPC.BudgetAuthorityEnabled() {
			t.Fatal("initialEnabled=true must remain active after disconnect")
		}
		if err := hostRPC.Call(context.Background(), budget.OpBudgetReserve, nil, nil); !errors.Is(err, ErrHostUnavailable) {
			t.Fatalf("Call while disconnected = %v, want ErrHostUnavailable", err)
		}
	})
}

func TestHostRPCDynamicRelayCreditAuthorizer(t *testing.T) {
	// Isolate budget key discovery so no ambient key exists on disk.
	t.Setenv(BudgetKeyPathEnv, "")
	isolateUserConfigDir(t)

	hostRPC := NewHostRPC(false)
	hostCreditAuth := NewHostRelayCreditAuthorizer(hostRPC, 2*time.Second)
	creditAuthProvider := func() RelayCreditAuthorizer {
		if hostRPC.BudgetAuthorityEnabled() {
			return hostCreditAuth
		}
		return nil
	}

	fixedNow := time.UnixMilli(1_900_000_000_000)
	h := newVerifyHarness(t, []string{"pkg/a.go compiles"}, func(deps *VerifyDeps) {
		deps.Now = func() time.Time { return fixedNow }
		deps.CreditAuthorizerProvider = creditAuthProvider
	})
	managed, err := NewManagedRunner(t.Context(), h.client, func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
		return &managedTestSession{}, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	managed.now = func() time.Time { return fixedNow }
	managed.SetCreditAuthorizerProvider(creditAuthProvider)
	t.Cleanup(func() { _ = managed.Close() })

	srv := New(io.Discard, Options{Posture: PostureHost, HostRPC: hostRPC})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- srv.Attach(context.Background(), inR, outW)
		_ = outW.Close()
	}()
	hc := startMockHostController(t, outR, inW, 401)

	// 1. Non-budget controller without a budget key must NOT be rejected by mustEnforce.
	if resp := hc.send(t, Request{
		ID:     "hello-plain",
		Op:     OpHello,
		Params: json.RawMessage(`{"protocol":1,"host":"plain-cli"}`),
	}); !resp.OK {
		t.Fatalf("plain hello failed: %+v", resp.Error)
	}
	if hostRPC.BudgetAuthorityEnabled() {
		t.Fatal("expected BudgetAuthorityEnabled() == false for plain controller")
	}
	if _, err := managed.authorizeBudgetEnvelope(context.Background(), "req-plain-spawn", "", 0); err != nil {
		t.Fatalf("non-budget managed authorizeBudgetEnvelope rejected: %v", err)
	}
	if err := h.runner.authorizeVerifyBudget(context.Background(), VerifyTaskParams{
		RequestID: "req-plain-verify",
		ItemID:    "t",
	}); err != nil {
		t.Fatalf("non-budget verify authorizeVerifyBudget rejected: %v", err)
	}
	if kinds := hc.recordedKinds(); len(kinds) != 0 {
		t.Fatalf("unexpected budget.authorize_credit calls before budget_authority: %v", kinds)
	}

	// 2. Negotiating hello.params.budget_authority: true immediately activates
	//    budget.authorize_credit on both ManagedRunner and VerifyRunner.
	if resp := hc.send(t, Request{
		ID:     "hello-budget",
		Op:     OpHello,
		Params: json.RawMessage(`{"protocol":1,"host":"gitpulse","budget_authority":true}`),
	}); !resp.OK {
		t.Fatalf("budget hello failed: %+v", resp.Error)
	}
	if !hostRPC.BudgetAuthorityEnabled() {
		t.Fatal("expected BudgetAuthorityEnabled() == true after budget_authority hello")
	}

	// Configure a signing key and valid envelope for both runners.
	key := budgetTestKey()
	managed.SetBudgetKey(key)
	h.runner.deps.BudgetKey = &key
	env, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
		V:                      1,
		RootTaskID:             "t",
		RemainingDepth:         2,
		RemainingSpawns:        2,
		RemainingVerifications: 2,
		USDCeilingNano:         5_000_000_000,
		ExpiresAtMs:            2_000_000_000_000,
		Issuer:                 "desktop",
	}, key)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := managed.authorizeBudgetEnvelope(context.Background(), "req-budget-spawn", env, 100_000_000); err != nil {
		t.Fatalf("budgeted managed authorizeBudgetEnvelope failed: %v", err)
	}
	if err := h.runner.authorizeVerifyBudget(context.Background(), VerifyTaskParams{
		RequestID:         "req-budget-verify",
		ItemID:            "t",
		BudgetEnvelope:    env,
		EstimatedCostNano: 100_000_000,
	}); err != nil {
		t.Fatalf("budgeted verify authorizeVerifyBudget failed: %v", err)
	}

	kinds := hc.recordedKinds()
	if len(kinds) != 2 || kinds[0] != "spawn" || kinds[1] != "verification" {
		t.Fatalf("budget.authorize_credit kinds = %v, want [spawn verification]", kinds)
	}

	_ = inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Attach returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Attach did not exit after EOF")
	}
}

// TestHostRPCBudgetAuthorityFailsClosedWhileDetached pins the fail-closed rule
// for the gap between a budget-authority host leaving and the next controller's
// hello: spend in that gap must go to the host broker and fail with
// ErrHostUnavailable, never fall back to running unbrokered. Only the next
// controller's own hello decides whether it brokers budget.
func TestHostRPCBudgetAuthorityFailsClosedWhileDetached(t *testing.T) {
	hostRPC := NewHostRPC(false)
	hostCreditAuth := NewHostRelayCreditAuthorizer(hostRPC, 2*time.Second)
	creditAuthProvider := func() RelayCreditAuthorizer {
		if hostRPC.BudgetAuthorityEnabled() {
			return hostCreditAuth
		}
		return nil
	}
	srv := New(io.Discard, Options{Posture: PostureHost, HostRPC: hostRPC})

	attach := func(hello string) (*mockHostController, io.WriteCloser, chan error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan error, 1)
		go func() {
			done <- srv.Attach(context.Background(), inR, outW)
			_ = outW.Close()
		}()
		hc := startMockHostController(t, outR, inW, 7)
		if hello != "" {
			if resp := hc.send(t, Request{ID: "hello", Op: OpHello, Params: json.RawMessage(hello)}); !resp.OK {
				t.Fatalf("hello failed: %+v", resp.Error)
			}
		}
		return hc, inW, done
	}
	detach := func(inW io.WriteCloser, done chan error) {
		_ = inW.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Attach returned error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Attach did not exit after EOF")
		}
	}

	_, inA, doneA := attach(`{"protocol":1,"host":"gitpulse","budget_authority":true}`)
	detach(inA, doneA)

	auth := creditAuthProvider()
	if auth == nil {
		t.Fatal("budget authority host detached: credit authorizer resolved to nil, so spend would run unbrokered")
	}
	_, err := auth.AuthorizeSpend(context.Background(), RelayCreditAuthRequest{RootTaskID: "t", Kind: "spawn", RequestID: "r", EstimatedCostNano: 1})
	if !errors.Is(err, ErrHostUnavailable) {
		t.Fatalf("AuthorizeSpend while detached = %v, want ErrHostUnavailable", err)
	}

	// A later controller that does not claim budget authority cannot lower
	// it: authority negotiated once is sticky for the life of the process.
	_, inB, doneB := attach(`{"protocol":1,"host":"plain-cli"}`)
	if creditAuthProvider() == nil {
		t.Fatal("controller B's hello without budget_authority lowered the negotiated authority")
	}
	detach(inB, doneB)
}

type hostRPCTestModule func(*Router) error

func (f hostRPCTestModule) Configure(r *Router) error { return f(r) }

// TestHostRPCUnblocksOnClientEOFBeforeDrain verifies that when a client closes
// its input stream (io.EOF), Server.attach unbinds hostRPC and closes pending
// host calls BEFORE pool.drain() waits for in-flight lanes. Pending
// Server.CallHost and concurrent HostRPC.Call must fail fast with
// ErrHostUnavailable instead of blocking until timeout, while accepted non-RPC
// lanes still finish and flush their owed responses.
func TestHostRPCUnblocksOnClientEOFBeforeDrain(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	hostRPC := NewHostRPC(false)

	var srv *Server
	callHostStarted := make(chan struct{})
	callHostErrCh := make(chan error, 1)
	drainStarted := make(chan struct{})
	releaseDrain := make(chan struct{})

	mod := hostRPCTestModule(func(r *Router) error {
		if err := r.Register("test.call_host", func(ctx context.Context, _ json.RawMessage) (any, *Error) {
			close(callHostStarted)
			callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			err := srv.CallHost(callCtx, "budget.reserve", map[string]any{"provider": "xai"}, nil)
			callHostErrCh <- err
			return map[string]any{"done": true}, nil
		}); err != nil {
			return err
		}
		return r.Register("work.scan.test_drain_flush", func(ctx context.Context, _ json.RawMessage) (any, *Error) {
			close(drainStarted)
			select {
			case <-releaseDrain:
			case <-ctx.Done():
				return nil, &Error{Code: ErrCancelled, Message: ctx.Err().Error()}
			}
			return map[string]any{"flushed": true}, nil
		})
	})

	srv = New(outW, Options{
		Posture: PostureHost,
		HostRPC: hostRPC,
		Modules: []Module{mod},
	})

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(context.Background(), inR)
		_ = outW.Close()
	}()

	// Drain responses from the server without ever answering reverse RPCs.
	responses := make(chan Response, 8)
	hostReqSeen := make(chan struct{}, 1)
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			var frame struct {
				ID     string          `json:"id"`
				Op     string          `json:"op"`
				OK     *bool           `json:"ok"`
				Result json.RawMessage `json:"result"`
				Error  *Error          `json:"error"`
			}
			if err := json.Unmarshal(sc.Bytes(), &frame); err != nil {
				continue
			}
			if frame.Op == "budget.reserve" {
				select {
				case hostReqSeen <- struct{}{}:
				default:
				}
				continue
			}
			if frame.OK != nil {
				responses <- Response{ID: frame.ID, OK: *frame.OK, Result: frame.Result, Error: frame.Error}
			}
		}
	}()

	writeReq := func(id, op string) {
		t.Helper()
		line, err := json.Marshal(Request{ID: id, Op: op})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inW.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}

	writeReq("req-call-host", "test.call_host")
	writeReq("req-drain-flush", "work.scan.test_drain_flush")

	select {
	case <-callHostStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("test.call_host did not start")
	}
	select {
	case <-hostReqSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("reverse RPC budget.reserve frame was not emitted")
	}
	select {
	case <-drainStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("work.scan.test_drain_flush did not start")
	}

	// Client closes stdin (io.EOF) while both lanes are active.
	if err := inW.Close(); err != nil {
		t.Fatal(err)
	}

	// Pending Server.CallHost must unblock immediately with ErrHostUnavailable
	// even while work.scan.test_drain_flush is still holding pool.drain().
	select {
	case err := <-callHostErrCh:
		if !errors.Is(err, ErrHostUnavailable) {
			t.Fatalf("pending Server.CallHost error = %v, want ErrHostUnavailable", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending Server.CallHost blocked through pool.drain() after client EOF")
	}

	// Concurrent HostRPC.Call during pool.drain() must also fail fast with
	// ErrHostUnavailable because hostRPC.Unbind(s) ran before pool.drain().
	concurrentCtx, concurrentCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer concurrentCancel()
	if err := hostRPC.Call(concurrentCtx, "budget.reserve", nil, nil); !errors.Is(err, ErrHostUnavailable) {
		t.Fatalf("concurrent HostRPC.Call during drain = %v, want ErrHostUnavailable", err)
	}

	// Release the non-RPC lane and verify its owed response is still flushed
	// before Serve returns.
	close(releaseDrain)

	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not finish after releasing drain lane")
	}

	got := map[string]Response{}
	deadline := time.After(2 * time.Second)
	for len(got) < 2 {
		select {
		case resp := <-responses:
			got[resp.ID] = resp
		case <-deadline:
			t.Fatalf("expected 2 flushed responses, got %d: %+v", len(got), got)
		}
	}
	if !got["req-drain-flush"].OK {
		t.Fatalf("non-RPC lane response was not OK: %+v", got["req-drain-flush"])
	}
}

func TestHostRPCTeardownNilAndAbortSafe(t *testing.T) {
	t.Run("nil hostRPC on EOF", func(t *testing.T) {
		inR, inW := io.Pipe()
		srv := New(io.Discard, Options{Posture: PostureHost})
		done := make(chan error, 1)
		go func() {
			done <- srv.Serve(context.Background(), inR)
		}()
		_ = inW.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Serve with nil HostRPC returned error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve with nil HostRPC did not exit on EOF")
		}
	})

	t.Run("context cancel unblocks pending CallHost", func(t *testing.T) {
		inR, inW := io.Pipe()
		defer func() { _ = inW.Close() }()
		hostRPC := NewHostRPC(false)
		var srv *Server
		callStarted := make(chan struct{})
		callErrCh := make(chan error, 1)
		mod := hostRPCTestModule(func(r *Router) error {
			return r.Register("test.call_host", func(ctx context.Context, _ json.RawMessage) (any, *Error) {
				close(callStarted)
				callErrCh <- srv.CallHost(context.Background(), "budget.reserve", nil, nil)
				return map[string]any{"done": true}, nil
			})
		})
		srv = New(io.Discard, Options{Posture: PostureHost, HostRPC: hostRPC, Modules: []Module{mod}})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- srv.Serve(ctx, inR)
		}()
		line, _ := json.Marshal(Request{ID: "1", Op: "test.call_host"})
		_, _ = inW.Write(append(line, '\n'))
		select {
		case <-callStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("test.call_host did not start")
		}
		cancel()
		select {
		case err := <-callErrCh:
			if !errors.Is(err, ErrHostUnavailable) {
				t.Fatalf("CallHost after cancel = %v, want ErrHostUnavailable", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("CallHost did not unblock on context cancel")
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Serve did not exit on context cancel")
		}
	})

	t.Run("stream abort unblocks pending CallHost", func(t *testing.T) {
		inR, inW := io.Pipe()
		defer func() { _ = inW.Close() }()
		hostRPC := NewHostRPC(false)
		var srv *Server
		callStarted := make(chan struct{})
		callErrCh := make(chan error, 1)
		mod := hostRPCTestModule(func(r *Router) error {
			return r.Register("test.call_host", func(ctx context.Context, _ json.RawMessage) (any, *Error) {
				close(callStarted)
				callErrCh <- srv.CallHost(context.Background(), "budget.reserve", nil, nil)
				return map[string]any{"done": true}, nil
			})
		})
		srv = New(io.Discard, Options{Posture: PostureHost, HostRPC: hostRPC, Modules: []Module{mod}})
		done := make(chan error, 1)
		go func() {
			done <- srv.Serve(context.Background(), inR)
		}()
		line, _ := json.Marshal(Request{ID: "1", Op: "test.call_host"})
		_, _ = inW.Write(append(line, '\n'))
		select {
		case <-callStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("test.call_host did not start")
		}
		abortErr := errors.New("stream aborted")
		srv.AbortStream(abortErr)
		select {
		case err := <-callErrCh:
			if !errors.Is(err, ErrHostUnavailable) {
				t.Fatalf("CallHost after AbortStream = %v, want ErrHostUnavailable", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("CallHost did not unblock on AbortStream")
		}
		select {
		case err := <-done:
			if !errors.Is(err, abortErr) {
				t.Fatalf("Serve error = %v, want %v", err, abortErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve did not exit on AbortStream")
		}
	})
}
