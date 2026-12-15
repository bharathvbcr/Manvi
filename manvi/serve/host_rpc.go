package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

// ErrBudgetExhausted is the wire error code returned by the host on a budget.*
// reverse RPC when a pre-flight reservation would exceed a daily or per-session
// spend cap. Matches budget.ErrCodeBudgetExhausted.
const ErrBudgetExhausted = "E_BUDGET_EXHAUSTED"

// ErrHostUnavailable is returned when a reverse RPC to the host cannot be sent
// because no controlling host connection is currently attached.
var ErrHostUnavailable = errors.New("host rpc channel unavailable")

// HostRPC coordinates reverse (harness -> host) RPC calls across either a
// single stdio Server or a SocketServer's active controller connection.
type HostRPC struct {
	mu             sync.Mutex
	active         *Server
	initialEnabled bool
	// latched is the hello-negotiated budget authority. It is a one-way latch
	// for the life of the process: once a host has claimed budget authority,
	// spend stays host-brokered across detaches and later controllers, and
	// only a restart clears it.
	latched atomic.Bool
}

// NewHostRPC creates a HostRPC broker. When initialEnabled is true (for
// example when GitPulse sets MANVI_HOST_BUDGET_RPC=1), budget authority is
// active immediately from process start even before a hello handshake and
// remains the floor across reconnects.
func NewHostRPC(initialEnabled bool) *HostRPC {
	return &HostRPC{initialEnabled: initialEnabled}
}

// Bind attaches s as the currently active host transport.
func (h *HostRPC) Bind(s *Server) {
	if h == nil || s == nil {
		return
	}
	h.mu.Lock()
	h.active = s
	h.mu.Unlock()
}

// Unbind detaches s if it is still the active host transport. It leaves the
// negotiated budget authority in place: while no host is attached, spend that
// a budget-authority host was brokering must fail closed with
// ErrHostUnavailable rather than run unbrokered.
func (h *HostRPC) Unbind(s *Server) {
	if h == nil || s == nil {
		return
	}
	h.mu.Lock()
	if h.active == s {
		h.active = nil
	}
	h.mu.Unlock()
}

// EnableBudgetAuthority latches host budget authority for this process.
func (h *HostRPC) EnableBudgetAuthority() {
	h.SetSessionBudgetAuthority(true)
}

// SetSessionBudgetAuthority applies a hello's budget_authority claim. true
// latches host budget authority for the life of the process; false (or an
// omitted field) is a no-op, so no later controller can lower authority that a
// host has negotiated: a controller that does not answer budget.* reverse RPCs
// gets its spend refused rather than run unbrokered. Only a restart clears it.
func (h *HostRPC) SetSessionBudgetAuthority(enabled bool) {
	if h != nil && enabled {
		h.latched.Store(true)
	}
}

// BudgetAuthorityEnabled reports whether host budget RPC enforcement is active:
// the startup floor (initialEnabled) or a hello-negotiated latch.
func (h *HostRPC) BudgetAuthorityEnabled() bool {
	return h != nil && (h.initialEnabled || h.latched.Load())
}

// Call sends a reverse RPC request to the currently attached host and decodes
// its JSON result into out (when non-nil). Fails closed if no host is attached.
func (h *HostRPC) Call(ctx context.Context, op string, params any, out any) error {
	if h == nil {
		return ErrHostUnavailable
	}
	h.mu.Lock()
	srv := h.active
	h.mu.Unlock()
	if srv == nil {
		return ErrHostUnavailable
	}
	return srv.CallHost(ctx, op, params, out)
}

// CallHost sends a single reverse RPC request on s's NDJSON stream and awaits
// the correlated Response from the host until ctx expires or the stream closes.
func (s *Server) CallHost(ctx context.Context, op string, params any, out any) error {
	if s == nil {
		return ErrHostUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var rawParams json.RawMessage
	if params != nil {
		encoded, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("encode host rpc %s params: %w", op, err)
		}
		rawParams = encoded
	}
	id := fmt.Sprintf("host-%d", s.hostCallSeq.Add(1))
	ch := make(chan Response, 1)

	s.hostCallMu.Lock()
	if s.hostClosed {
		s.hostCallMu.Unlock()
		return ErrHostUnavailable
	}
	if s.pendingHostCalls == nil {
		s.pendingHostCalls = make(map[string]chan Response)
	}
	s.pendingHostCalls[id] = ch
	s.hostCallMu.Unlock()

	defer func() {
		s.hostCallMu.Lock()
		delete(s.pendingHostCalls, id)
		s.hostCallMu.Unlock()
	}()

	if err := s.writeHostRequest(Request{ID: id, Op: op, Params: rawParams}); err != nil {
		return fmt.Errorf("write host rpc %s: %w", op, err)
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return ErrHostUnavailable
		}
		if !resp.OK {
			if resp.Error != nil {
				return resp.Error
			}
			return &Error{Code: ErrInternal, Message: fmt.Sprintf("host rpc %s failed without error body", op)}
		}
		if out != nil && len(resp.Result) > 0 && string(resp.Result) != "null" {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("decode host rpc %s result: %w", op, err)
			}
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) writeHostRequest(req Request) error {
	encoded, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if !s.writeFrame(encoded) {
		return errStreamClosed
	}
	return nil
}

func (s *Server) deliverHostResponse(resp Response) {
	s.hostCallMu.Lock()
	ch := s.pendingHostCalls[resp.ID]
	delete(s.pendingHostCalls, resp.ID)
	s.hostCallMu.Unlock()
	if ch != nil {
		select {
		case ch <- resp:
		default:
		}
	}
}

func (s *Server) openHostCalls() {
	s.hostCallMu.Lock()
	s.hostClosed = false
	s.hostCallMu.Unlock()
}

func (s *Server) closePendingHostCalls() {
	s.hostCallMu.Lock()
	s.hostClosed = true
	for id, ch := range s.pendingHostCalls {
		close(ch)
		delete(s.pendingHostCalls, id)
	}
	s.hostCallMu.Unlock()
}
