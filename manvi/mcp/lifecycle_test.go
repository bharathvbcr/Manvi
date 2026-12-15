package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordingStdin is a stdin that captures every frame written to it.
type recordingStdin struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (r *recordingStdin) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}
func (r *recordingStdin) Close() error { return nil }
func (r *recordingStdin) frames() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := strings.TrimSpace(r.buf.String())
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func newWiredClient() (*Client, *recordingStdin) {
	in := &recordingStdin{}
	return &Client{
		cfg:     ServerConfig{Name: "t", Timeout: time.Second},
		stdin:   in,
		pending: map[int64]chan *Response{},
		doneCh:  make(chan struct{}),
	}, in
}

func TestServerRequestsAreAnswered(t *testing.T) {
	cases := []struct {
		name, frame, wantID string
		wantResult          bool
		wantCode            int
	}{
		{"ping", `{"jsonrpc":"2.0","id":7,"method":"ping"}`, `7`, true, 0},
		{"roots", `{"jsonrpc":"2.0","id":"r-1","method":"roots/list"}`, `"r-1"`, true, 0},
		{"sampling without jsonrpc member", `{"method":"sampling/createMessage","id":1}`, `1`, false, CodeMethodNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, in := newWiredClient()
			c.dispatch([]byte(tc.frame))
			fr := in.frames()
			if len(fr) != 1 {
				t.Fatalf("server request was not answered exactly once: %q", fr)
			}
			var got struct {
				ID     json.RawMessage `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *RPCError       `json:"error"`
			}
			if err := json.Unmarshal([]byte(fr[0]), &got); err != nil {
				t.Fatal(err)
			}
			if string(got.ID) != tc.wantID {
				t.Fatalf("reply id %s, want %s", got.ID, tc.wantID)
			}
			if tc.wantResult && (len(got.Result) == 0 || got.Error != nil) {
				t.Fatalf("%s must get a result, got %s", tc.name, fr[0])
			}
			if tc.name == "ping" && string(got.Result) != "{}" {
				t.Fatalf("ping must get an empty result, got %s", fr[0])
			}
			if tc.name == "roots" && string(got.Result) != `{"roots":[]}` {
				t.Fatalf("roots/list with no roots must get empty roots array, got %s", fr[0])
			}
			if !tc.wantResult && (got.Error == nil || got.Error.Code != tc.wantCode) {
				t.Fatalf("want error %d, got %s", tc.wantCode, fr[0])
			}
		})
	}
}

func TestServerNotificationsGetNoReply(t *testing.T) {
	c, in := newWiredClient()
	c.dispatch([]byte(`{"jsonrpc":"2.0","method":"notifications/message","params":{}}`))
	c.dispatch([]byte(`{"jsonrpc":"2.0","id":null,"method":"ping"}`))
	if fr := in.frames(); len(fr) != 0 {
		t.Fatalf("notification was answered: %q", fr)
	}
}

func TestInitializeAdvertisesRootsAndServesRootsLifecycle(t *testing.T) {
	c, in := newWiredClient()
	initial := []Root{{URI: "file:///workspace/repo", Name: "repo"}}
	c.roots = initial

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _ = c.Initialize(ctx)

	frames := in.frames()
	if len(frames) == 0 {
		t.Fatal("expected initialize request frame")
	}
	var initReq struct {
		Method string           `json:"method"`
		Params InitializeParams `json:"params"`
	}
	if err := json.Unmarshal([]byte(frames[0]), &initReq); err != nil {
		t.Fatalf("decode initialize request: %v", err)
	}
	if initReq.Method != "initialize" {
		t.Fatalf("first frame method = %q, want initialize", initReq.Method)
	}
	if initReq.Params.Capabilities.Roots == nil || !initReq.Params.Capabilities.Roots.ListChanged {
		t.Fatalf("initialize must advertise capabilities.roots.listChanged=true, got: %s", frames[0])
	}
	if initReq.Params.Capabilities.Sampling != nil {
		t.Fatalf("initialize must not advertise sampling capability: %s", frames[0])
	}

	// Answer roots/list with active file:// roots.
	c.dispatch([]byte(`{"jsonrpc":"2.0","id":"r-42","method":"roots/list"}`))
	frames = in.frames()
	var listResp struct {
		ID     json.RawMessage `json:"id"`
		Result ListRootsResult `json:"result"`
		Error  *RPCError       `json:"error"`
	}
	if err := json.Unmarshal([]byte(frames[len(frames)-1]), &listResp); err != nil {
		t.Fatalf("decode roots/list response: %v", err)
	}
	if listResp.Error != nil || string(listResp.ID) != `"r-42"` {
		t.Fatalf("unexpected roots/list reply: %s", frames[len(frames)-1])
	}
	if len(listResp.Result.Roots) != 1 || listResp.Result.Roots[0] != initial[0] {
		t.Fatalf("roots/list = %+v, want %+v", listResp.Result.Roots, initial)
	}

	// Updating roots emits notifications/roots/list_changed and updates subsequent roots/list.
	updated := []Root{
		{URI: "file:///workspace/repo", Name: "repo"},
		{URI: "file:///workspace/other", Name: "other"},
	}
	if err := c.SetRoots(updated); err != nil {
		t.Fatalf("SetRoots: %v", err)
	}
	frames = in.frames()
	var notif Notification
	if err := json.Unmarshal([]byte(frames[len(frames)-1]), &notif); err != nil {
		t.Fatalf("decode roots notification: %v", err)
	}
	if notif.Method != "notifications/roots/list_changed" {
		t.Fatalf("last frame method = %q, want notifications/roots/list_changed", notif.Method)
	}

	// Setting identical roots again does not emit a duplicate notification.
	before := len(in.frames())
	if err := c.SetRoots(updated); err != nil {
		t.Fatalf("SetRoots idempotent: %v", err)
	}
	if after := len(in.frames()); after != before {
		t.Fatalf("idempotent SetRoots emitted %d extra frame(s)", after-before)
	}
}

func TestCancelledCallSendsNotificationsCancelled(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			c, in := newWiredClient()
			ctx := context.Background()
			if mode == "cancel" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				time.AfterFunc(30*time.Millisecond, cancel)
			} else {
				c.cfg.Timeout = 30 * time.Millisecond
			}
			err := c.Call(ctx, "tools/call", map[string]any{"name": "x"}, nil)
			if err == nil {
				t.Fatal("call with no reply succeeded")
			}
			fr := in.frames()
			if len(fr) != 2 {
				t.Fatalf("want request then cancellation, got %q", fr)
			}
			var n struct {
				Method string `json:"method"`
				Params struct {
					RequestID int64 `json:"requestId"`
				} `json:"params"`
			}
			if json.Unmarshal([]byte(fr[1]), &n) != nil || n.Method != "notifications/cancelled" || n.Params.RequestID != 1 {
				t.Fatalf("second frame is not a cancellation of request 1: %s", fr[1])
			}
			// A late reply is recorded and not delivered anywhere.
			c.dispatch([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
			if len(c.Diagnostics()) == 0 || !strings.Contains(strings.Join(c.Diagnostics(), "\n"), "no longer pending") {
				t.Fatalf("late reply was not recorded: %v", c.Diagnostics())
			}
		})
	}
}

func TestInitializeIsNeverCancelled(t *testing.T) {
	c, in := newWiredClient()
	c.cfg.Timeout = 20 * time.Millisecond
	_, _ = c.Initialize(context.Background())
	for _, f := range in.frames() {
		if strings.Contains(f, "notifications/cancelled") {
			t.Fatalf("initialize was cancelled: %s", f)
		}
	}
}

func TestCallCeilingCapsLongerParentDeadline(t *testing.T) {
	c, in := newWiredClient()
	c.cfg.Timeout = 50 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := c.Call(ctx, "tools/call", map[string]any{"name": "x"}, nil)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Call err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("Call took %v, want < 200ms (server Timeout 50ms must cap 500ms parent deadline)", elapsed)
	}

	fr := in.frames()
	if len(fr) != 2 {
		t.Fatalf("want request then cancellation, got %q", fr)
	}
	var n struct {
		Method string `json:"method"`
		Params struct {
			RequestID int64 `json:"requestId"`
		} `json:"params"`
	}
	if json.Unmarshal([]byte(fr[1]), &n) != nil || n.Method != "notifications/cancelled" || n.Params.RequestID != 1 {
		t.Fatalf("second frame is not a cancellation of request 1: %s", fr[1])
	}
}

func TestCallRespectsShorterParentDeadline(t *testing.T) {
	c, _ := newWiredClient()
	c.cfg.Timeout = 500 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := c.Call(ctx, "tools/call", map[string]any{"name": "x"}, nil)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Call err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("Call took %v, want < 200ms (50ms parent deadline must trigger before 500ms server Timeout)", elapsed)
	}
}

func TestInitializeCeilingCapsLongerParentDeadline(t *testing.T) {
	c, in := newWiredClient()
	c.cfg.Timeout = 50 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := c.Initialize(ctx)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Initialize err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("Initialize took %v, want < 200ms (server Timeout 50ms must cap 500ms parent deadline)", elapsed)
	}
	for _, f := range in.frames() {
		if strings.Contains(f, "notifications/cancelled") {
			t.Fatalf("initialize must not send notifications/cancelled: %s", f)
		}
	}
}

func TestCallToolAndReadResourceRespectTimeoutSecondsUnderTurnDeadline(t *testing.T) {
	cases := []struct {
		name string
		call func(ctx context.Context, c *Client) error
	}{
		{
			name: "CallTool",
			call: func(ctx context.Context, c *Client) error {
				_, err := c.CallTool(ctx, "stalled", nil)
				return err
			},
		},
		{
			name: "ReadResource",
			call: func(ctx context.Context, c *Client) error {
				_, err := c.ReadResource(ctx, "file:///stalled")
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, in := newWiredClient()
			c.cfg.Timeout = 0
			c.cfg.TimeoutSeconds = 1
			c.initResult = &InitializeResult{}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
			defer cancel()

			start := time.Now()
			err := tc.call(ctx, c)
			elapsed := time.Since(start)

			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s err = %v, want context.DeadlineExceeded", tc.name, err)
			}
			if elapsed >= 5*time.Second {
				t.Fatalf("%s took %v, want < 5s (TimeoutSeconds=1 must cap 30m parent deadline)", tc.name, elapsed)
			}
			fr := in.frames()
			if len(fr) != 2 || !strings.Contains(fr[1], `"notifications/cancelled"`) {
				t.Fatalf("%s frames = %q, want request followed by notifications/cancelled", tc.name, fr)
			}
		})
	}
}
