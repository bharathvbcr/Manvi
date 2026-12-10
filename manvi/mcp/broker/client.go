package broker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

// DialOptions configures how a session connects to (or starts) the local broker.
type DialOptions struct {
	SocketPath    string
	WorkspaceRoot string
	ConfigSource  mcp.ConfigSource
	// AutoStart spawns the broker daemon on demand when the socket is unreachable.
	AutoStart bool
	// BrokerBinary is the executable to launch for AutoStart (defaults to os.Executable()).
	BrokerBinary string
	// IdleTimeout is passed to an auto-started broker daemon.
	IdleTimeout time.Duration
	// DialTimeout bounds initial connection / auto-start wait.
	DialTimeout time.Duration
}

// Client is a session's IPC handle to the persistent local MCP catalog broker.
// It fails closed whenever the broker is unreachable.
type Client struct {
	opts DialOptions

	mu        sync.Mutex
	conn      net.Conn
	reader    *bufio.Reader
	enc       *json.Encoder
	reqID     atomic.Int64
	subConn   net.Conn
	subCancel context.CancelFunc
	closed    bool
}

// Dial connects to an existing local MCP catalog broker and registers the
// caller's workspace root. Fails closed if the broker is unreachable.
func Dial(ctx context.Context, opts DialOptions) (*Client, error) {
	if opts.SocketPath == "" {
		p, err := DefaultSocketPath()
		if err != nil {
			return nil, err
		}
		opts.SocketPath = p
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = 3 * time.Second
	}
	c := &Client{opts: opts}
	if err := c.connect(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// DialOrStart connects to the local MCP catalog broker, starting it on demand
// if AutoStart is true and no broker is currently listening. Fails closed if
// the broker still cannot be reached.
func DialOrStart(ctx context.Context, opts DialOptions) (*Client, error) {
	if opts.SocketPath == "" {
		p, err := DefaultSocketPath()
		if err != nil {
			return nil, err
		}
		opts.SocketPath = p
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = 3 * time.Second
	}
	c, err := Dial(ctx, opts)
	if err == nil {
		return c, nil
	}
	if !opts.AutoStart {
		return nil, err
	}
	if startErr := startBrokerProcess(opts); startErr != nil {
		return nil, fmt.Errorf("broker: unreachable (%v) and auto-start failed: %w", err, startErr)
	}
	deadline := time.Now().Add(opts.DialTimeout)
	for time.Now().Before(deadline) {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		c, err = Dial(ctx, opts)
		if err == nil {
			return c, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil, fmt.Errorf("broker: timed out waiting for auto-started broker at %s: %w", opts.SocketPath, err)
}

func startBrokerProcess(opts DialOptions) error {
	bin := opts.BrokerBinary
	if bin == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		bin = exe
	}
	args := []string{"mcp-broker", "--socket", opts.SocketPath}
	if opts.IdleTimeout > 0 {
		args = append(args, "--idle-timeout", opts.IdleTimeout.String())
	}
	cmd := exec.Command(bin, args...) // #nosec G204 -- invokes own manvi binary
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return err
	}
	// Detach so the persistent broker outlives the spawning session.
	_ = cmd.Process.Release()
	return nil
}

func (c *Client) connect(ctx context.Context) error {
	dialer := net.Dialer{Timeout: c.opts.DialTimeout}
	conn, err := dialer.DialContext(ctx, "unix", c.opts.SocketPath)
	if err != nil {
		return fmt.Errorf("broker: connecting to %s: %w", c.opts.SocketPath, err)
	}
	c.conn = conn
	c.reader = bufio.NewReaderSize(conn, 64<<10)
	c.enc = json.NewEncoder(conn)

	var regRes RegisterResult
	if err := c.callLocked(ctx, "session/register", RegisterParams{
		WorkspaceRoot: c.opts.WorkspaceRoot,
		ConfigSource:  c.opts.ConfigSource,
	}, &regRes); err != nil {
		_ = conn.Close()
		c.conn = nil
		return err
	}
	return nil
}

func (c *Client) call(ctx context.Context, method string, params any, out any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil {
		return fmt.Errorf("broker: client is closed or disconnected")
	}
	return c.callLocked(ctx, method, params, out)
}

func (c *Client) callLocked(ctx context.Context, method string, params any, out any) error {
	if ctx != nil {
		if deadline, ok := ctx.Deadline(); ok {
			_ = c.conn.SetDeadline(deadline)
			defer func() { _ = c.conn.SetDeadline(time.Time{}) }()
		}
	}
	var rawParams json.RawMessage
	if params != nil {
		var err error
		rawParams, err = json.Marshal(params)
		if err != nil {
			return err
		}
	}
	id := c.reqID.Add(1)
	if err := c.enc.Encode(Envelope{ID: id, Method: method, Params: rawParams}); err != nil {
		return fmt.Errorf("broker: writing %s: %w", method, err)
	}
	line, err := c.reader.ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("broker: reading %s reply: %w", method, err)
	}
	if len(line) > MaxPayloadBytes {
		return fmt.Errorf("broker: reply for %s exceeded %d-byte cap", method, MaxPayloadBytes)
	}
	var resp Envelope
	if err := json.Unmarshal(line, &resp); err != nil {
		return fmt.Errorf("broker: decoding %s reply: %w", method, err)
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	if out != nil && len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, out); err != nil {
			return fmt.Errorf("broker: decoding %s result: %w", method, err)
		}
	}
	return nil
}

// Catalog fetches the current bounded catalog snapshot for this workspace.
func (c *Client) Catalog(ctx context.Context) (CatalogSnapshot, error) {
	var snap CatalogSnapshot
	err := c.call(ctx, "catalog/get", nil, &snap)
	return snap, err
}

// Subscribe opens a live catalog subscription on a dedicated IPC connection.
// It delivers the initial CatalogSnapshot synchronously via onUpdate before
// returning, and then invokes onUpdate for every pushed tools/list_changed or
// trust-revocation update until ctx is cancelled or Close is called.
func (c *Client) Subscribe(ctx context.Context, onUpdate func(CatalogSnapshot)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	dialer := net.Dialer{Timeout: c.opts.DialTimeout}
	conn, err := dialer.DialContext(ctx, "unix", c.opts.SocketPath)
	if err != nil {
		return fmt.Errorf("broker: subscribing to %s: %w", c.opts.SocketPath, err)
	}
	reader := bufio.NewReaderSize(conn, 64<<10)
	enc := json.NewEncoder(conn)

	// Register workspace on the subscription connection.
	regParams, _ := json.Marshal(RegisterParams{
		WorkspaceRoot: c.opts.WorkspaceRoot,
		ConfigSource:  c.opts.ConfigSource,
	})
	if err := enc.Encode(Envelope{ID: 1, Method: "session/register", Params: regParams}); err != nil {
		_ = conn.Close()
		return err
	}
	line, err := reader.ReadBytes('\n')
	if err != nil {
		_ = conn.Close()
		return err
	}
	var regResp Envelope
	if err := json.Unmarshal(line, &regResp); err != nil || regResp.Error != "" {
		_ = conn.Close()
		if regResp.Error != "" {
			return errors.New(regResp.Error)
		}
		return err
	}

	// Subscribe and read initial catalog snapshot.
	if err := enc.Encode(Envelope{ID: 2, Method: "catalog/subscribe"}); err != nil {
		_ = conn.Close()
		return err
	}
	line, err = reader.ReadBytes('\n')
	if err != nil {
		_ = conn.Close()
		return err
	}
	var subResp Envelope
	if err := json.Unmarshal(line, &subResp); err != nil {
		_ = conn.Close()
		return err
	}
	if subResp.Error != "" {
		_ = conn.Close()
		return errors.New(subResp.Error)
	}
	var initial CatalogSnapshot
	if err := json.Unmarshal(subResp.Result, &initial); err != nil {
		_ = conn.Close()
		return err
	}
	if onUpdate != nil {
		onUpdate(initial)
	}

	subCtx, cancel := context.WithCancel(ctx)
	c.mu.Lock()
	if c.subConn != nil {
		_ = c.subConn.Close()
	}
	if c.subCancel != nil {
		c.subCancel()
	}
	c.subConn = conn
	c.subCancel = cancel
	c.mu.Unlock()

	go func() {
		<-subCtx.Done()
		_ = conn.Close()
	}()

	go func() {
		defer func() { _ = conn.Close() }()
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			if len(line) > MaxPayloadBytes {
				continue
			}
			var ev Envelope
			if json.Unmarshal(line, &ev) != nil || ev.Event != "catalog/updated" {
				continue
			}
			var snap CatalogSnapshot
			if json.Unmarshal(ev.Result, &snap) != nil {
				continue
			}
			if onUpdate != nil {
				onUpdate(snap)
			}
		}
	}()
	return nil
}

// ListTools lists tools from one server (if serverName != "") or all servers.
func (c *Client) ListTools(ctx context.Context, serverName string) (ListToolsResult, error) {
	var res ListToolsResult
	err := c.call(ctx, "tools/list", ListToolsParams{ServerName: serverName}, &res)
	return res, err
}

// CallTool invokes a tool on a warm MCP server managed by the broker.
func (c *Client) CallTool(ctx context.Context, serverName, toolName string, args map[string]any) (CallToolResponse, error) {
	var res CallToolResponse
	err := c.call(ctx, "tools/call", CallToolParams{
		ServerName: serverName,
		ToolName:   toolName,
		Arguments:  args,
	}, &res)
	return res, err
}

// ListResources lists resources from a named MCP server.
func (c *Client) ListResources(ctx context.Context, serverName string) (ListResourcesResult, error) {
	var res ListResourcesResult
	err := c.call(ctx, "resources/list", ListResourcesParams{ServerName: serverName}, &res)
	return res, err
}

// ReadResource reads a resource URI from a named MCP server.
func (c *Client) ReadResource(ctx context.Context, serverName, uri string) (ReadResourceResult, error) {
	var res ReadResourceResult
	err := c.call(ctx, "resources/read", ReadResourceParams{ServerName: serverName, URI: uri}, &res)
	return res, err
}

// Close closes the client's RPC and subscription connections.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	if c.subCancel != nil {
		c.subCancel()
		c.subCancel = nil
	}
	if c.subConn != nil {
		_ = c.subConn.Close()
		c.subConn = nil
	}
	if c.conn != nil {
		err := c.conn.Close()
		c.conn = nil
		return err
	}
	return nil
}
